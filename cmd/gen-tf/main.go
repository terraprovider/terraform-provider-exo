// Command gen-tf generates terraform-plugin-framework resources for the
// Exchange Online provider from the go-exoscc cmdlet catalog. It is the
// EXO-specific frontend to the reusable tf-msadmin/genframework engine: it turns
// CRUD-complete nouns (New+Get+Set+Remove) into normalized genframework.Resource
// values and writes the emitted files into internal/provider.
//
//	go run ./cmd/gen-tf                 # generate every CRUD-complete noun
//	go run ./cmd/gen-tf -noun RoleGroup # just one (for iterating)
//	go run ./cmd/gen-tf -out /tmp/x     # write elsewhere
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/terraprovider/go-exoscc/spec"
	"github.com/terraprovider/tf-msadmin/genframework"
)

func main() {
	var only, out string
	flag.StringVar(&only, "noun", "", "generate only this noun (default: all CRUD-complete)")
	flag.StringVar(&out, "out", "internal/provider", "output directory")
	flag.Parse()

	cat, err := spec.EXO()
	check(err)

	cfg := genframework.Config{
		Package:        "provider",
		ClientsImport:  "github.com/terraprovider/terraform-provider-exo/internal/clients",
		ClientField:    "EXO",
		BindingsImport: "github.com/terraprovider/go-exoscc/exo",
		BindingsPkg:    "exo",
	}

	byNoun := cat.ByNoun()
	var resources []genframework.Resource
	var skipped []string
	conflicts := map[string][][2]string{}
	for _, noun := range cat.CRUDComplete() {
		if only != "" && noun != only {
			continue
		}
		r, ok, reason := buildResource(noun, byNoun[noun], byNoun)
		if !ok {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", noun, reason))
			continue
		}
		resources = append(resources, r)
		if pairs := switchConflicts(byNoun[noun]["New"], r.Attributes); len(pairs) > 0 {
			conflicts[noun] = pairs
		}
	}

	// Config resources: Get+Set nouns with no New (org singletons + per-object
	// configs like Set-AdminAuditLogConfig / Set-CASMailbox).
	var configCount int
	for _, noun := range configNouns(byNoun) {
		if only != "" && noun != only {
			continue
		}
		r, ok, reason := buildConfigResource(noun, byNoun[noun])
		if !ok {
			skipped = append(skipped, fmt.Sprintf("%s config (%s)", noun, reason))
			continue
		}
		resources = append(resources, r)
		configCount++
	}
	fmt.Printf("(%d config resources)\n", configCount)

	// Read-only lookup objects: Get-only nouns (with -Identity) that are real
	// objects (not reports/diagnostics/sub-collections) become json data sources.
	var jsonDSCount int
	for _, noun := range jsonObjectNouns(byNoun) {
		if only != "" && noun != only {
			continue
		}
		resources = append(resources, buildJSONDataSource(noun, byNoun[noun]))
		jsonDSCount++
	}
	fmt.Printf("(%d json data sources)\n", jsonDSCount)

	files, err := genframework.Generate(cfg, resources)
	check(err)
	validators, err := genValidators(conflicts)
	check(err)
	files = append(files, genframework.File{Name: "zz_generated_validators.go", Content: validators})

	check(os.MkdirAll(out, 0o755))
	for _, f := range files {
		check(os.WriteFile(filepath.Join(out, f.Name), f.Content, 0o644))
	}
	fmt.Printf("generated %d resource(s), %d file(s) -> %s\n", len(resources), len(files), out)
	if len(skipped) > 0 {
		sort.Strings(skipped)
		fmt.Printf("skipped %d noun(s):\n  %s\n", len(skipped), strings.Join(skipped, "\n  "))
	}
}

// sparseWrite: every generated resource sends only what the operator set
// (create) or changed (update), like the cmdlets themselves. Typed *bool/*int64
// fields make false/0 sendable, so a full re-send would also write values that
// were only read back — e.g. 0 for a deprecated property Get no longer returns
// (EndUserSpamNotificationFrequency), which Set rejects as out of range.

// namingParam lists New-mandatory params that name the object. Set accepts
// them as a rename, which can change the identity the provider reads back, so
// they force replacement instead.
var namingParam = map[string]bool{"Name": true, "ScheduleName": true}

// buildResource maps a noun's CRUD cmdlets into a genframework.Resource.
func buildResource(noun string, verbs map[string]spec.Cmdlet, byNoun map[string]map[string]spec.Cmdlet) (genframework.Resource, bool, string) {
	newCmd := verbs["New"]
	getCmd := verbs["Get"]
	setCmd := verbs["Set"]
	removeCmd := verbs["Remove"]

	// Per-operation lookup key. Get and Remove must be able to target the object;
	// Set may take no key (an org-wide setter such as Set-AvailabilityConfig).
	readKey := identityFieldFor(getCmd, noun)
	removeKey := identityFieldFor(removeCmd, noun)
	if readKey == "" || removeKey == "" {
		return genframework.Resource{}, false, "no lookup key on Get/Remove"
	}
	setKey := identityFieldFor(setCmd, noun)

	inNew := paramSet(newCmd)
	inSet := paramSet(setCmd)

	// Union of New and Set params, in a stable order.
	names := unionKeys(inNew, inSet)

	idExclude := map[string]bool{"Identity": true, readKey: true, removeKey: true}
	if setKey != "" {
		idExclude[setKey] = true
	}

	// A members sub-collection (Get-/Update-<Noun>Member) is handled separately;
	// exclude the main noun's Members param so it isn't also a plain attribute.
	members := memberCollection(noun, byNoun)
	if members != nil {
		idExclude["Members"] = true
		idExclude["Member"] = true
	}

	var attrs []genframework.Attribute
	for _, name := range names {
		if skipParam(name) || idExclude[name] {
			continue
		}
		p := firstParam(name, newCmd, setCmd)
		at := attrType(p)
		field := exportName(name)
		_, inC := inNew[name]
		_, inU := inSet[name]
		mandatory := inC && newCmd.Parameters != nil && mandatoryIn(newCmd, name)
		required := mandatory && mandatoryInEverySet(newCmd, name)
		// New and Set bind the parameter differently (e.g. a -SkipReports switch on
		// New but a Boolean on Set): one attribute cannot write both fields, so
		// it follows New and becomes create-time only.
		kindConflict := inC && inU && firstParam(name, newCmd).Kind() != firstParam(name, setCmd).Kind()
		// A parameter mandatory on New but also accepted by Set (e.g. DKIM
		// -Enabled) is updated in place. Naming params stay replace-only: Set
		// renames the object, and the name often is its identity. So do
		// mandatory switches: they select a parameter set (e.g. Set-Mailbox
		// -PublicFolder) rather than change a setting. And a Set without its own
		// identity key may locate the object through a mandatory param (e.g.
		// the rule-pack ID inside Set-ClassificationRuleCollection -FileData).
		selector := mandatory && firstParam(name, newCmd).Kind() == spec.KindSwitch
		inPlace := inU && setKey != "" && !namingParam[name] && !selector
		// A bool that only New takes may still be switched in place by
		// Enable-/Disable-<Noun> (e.g. a rule's -Enabled).
		var toggle *genframework.Toggle
		if inC && !inU && !mandatory && attrType(p) == genframework.TypeBool {
			toggle = toggleFor(name, noun, verbs)
		}
		replace := (mandatory && !inPlace) || (inC && !inU && toggle == nil) || kindConflict
		if replace {
			inU = false // replace-only attributes are never updated in place
		}
		attrs = append(attrs, genframework.Attribute{
			TFName:       tfName(field),
			Field:        field,
			APIName:      field,
			Type:         at,
			Required:     required,
			Computed:     !required,
			Sensitive:    sensitive(name) || writeOnly(p),
			WriteOnly:    writeOnly(p),
			Replace:      replace,
			Description:  describe(name, p),
			InCreate:     inC,
			InUpdate:     inU,
			Object:       p.Kind() == spec.KindAny,
			PointerParam: isPointer(p),
			Delta:        at == genframework.TypeStringSet && inU && firstParam(name, setCmd).DeltaCapable(), // clear via Remove delta
			// Only a Set-only attribute can be part of the create follow-up.
			SkipSetAfterCreate: inU && !inC && createFollowUpExclusions[noun][name] != "",
			Toggle:             toggle,
			StateField:         stateField(toggle),
		})
		mailboxType(noun, name, selector, &attrs[len(attrs)-1])
		readOverride(noun, name, &attrs[len(attrs)-1])
	}
	if !hasCreateAttr(attrs) {
		return genframework.Resource{}, false, "no mappable create parameters"
	}

	identityRead := ""
	if readKey != "Identity" {
		identityRead = exportName(readKey)
	}
	return genframework.Resource{
		Noun:              noun,
		TFName:            pascalToSnake(noun),
		Description:       fmt.Sprintf("Manages the %s object via %s / %s / %s / %s.", noun, newCmd.Cmdlet, getCmd.Cmdlet, setCmd.Cmdlet, removeCmd.Cmdlet),
		IdentityReadField: identityRead,
		Attributes:        attrs,
		Create:            op(newCmd, ""),
		Read:              readOp(getCmd, exportName(readKey)),
		Update:            op(setCmd, exportNameOrEmpty(setKey)),
		Delete:            op(removeCmd, exportName(removeKey)),
		Members:           members,
		Plural:            true, // also expose a list-all data source
		SparseWrite:       true, // see sparseWrite
		// New-* and Set-* take different parameters (New-Mailbox has no
		// -HiddenFromAddressListsEnabled, -EmailAddresses, -GrantSendOnBehalfTo): the
		// attributes only Set-* accepts are written by a follow-up call in Create.
		SetAfterCreate: createFollowUpExclusions[noun][wholeNoun] == "",
	}, true, ""
}

// wholeNoun is the createFollowUpExclusions key that excludes a noun as a whole.
const wholeNoun = "*"

// createFollowUpExclusions keeps Set-only parameters out of the Set-* that
// Create sends right after New-* (genframework Resource.SetAfterCreate): by
// noun, then by parameter, or by wholeNoun for every parameter of the noun.
// The value is the reason. An excluded parameter behaves as without the
// follow-up: Create does not send it, and the first update writes it.
var createFollowUpExclusions = map[string]map[string]string{
	"MigrationBatch": {
		wholeNoun: "its Set-only parameters (-AddUsers, -ApproveSkippedItems, -SyncNow, -Update) are action switches: they start an action on a batch, they do not configure a new one",
	},
	"RetentionPolicyTag": {
		"Mailbox":           "parameter set ParameterSetMailboxTask, which has no -Identity: Exchange cannot take it in a call that addresses the tag",
		"OptionalInMailbox": "parameter set ParameterSetMailboxTask, which has no -Identity: Exchange cannot take it in a call that addresses the tag",
	},
	"MailboxRestoreRequest": {
		"RehomeRequest": "parameter set Rehome, which has no -Identity: Exchange cannot take it in a call that addresses the request",
	},
	"ReportSchedule": {
		"ScheduleID": "parameter set ScheduledId, which has no -Identity: Exchange cannot take it in a call that addresses the schedule",
	},
}

// toggleFor returns the Enable-/Disable-<Noun> pair that switches the bool
// param name in place, or nil. Only -Enabled qualifies, and only when both
// cmdlets target the object by -Identity and need nothing else (e.g.
// Enable-SafeLinksRule; Enable-TransportRule's optional -Mode is ignored).
func toggleFor(name, noun string, verbs map[string]spec.Cmdlet) *genframework.Toggle {
	if name != "Enabled" {
		return nil
	}
	en, okE := verbs["Enable"]
	dis, okD := verbs["Disable"]
	if !okE || !okD || !identityOnly(en) || !identityOnly(dis) {
		return nil
	}
	e, d := goName(en.Cmdlet), goName(dis.Cmdlet)
	return &genframework.Toggle{
		EnableMethod: e, EnableParams: e + "Params",
		DisableMethod: d, DisableParams: d + "Params",
		IdentityField: "Identity",
	}
}

// identityOnly reports whether c takes -Identity and has no other mandatory
// (non-plumbing) parameter.
func identityOnly(c spec.Cmdlet) bool {
	hasID := false
	for _, p := range c.Parameters {
		switch {
		case p.Name == "Identity":
			hasID = true
		case p.Mandatory() && !skipParam(p.Name):
			return false
		}
	}
	return hasID
}

// stateField is the read-back property for a toggled attribute: Exchange rule
// objects report State ("Enabled"/"Disabled") rather than a bool Enabled. The
// generated read falls back to Enabled for objects without State (e.g. journal
// rules).
func stateField(t *genframework.Toggle) string {
	if t == nil {
		return ""
	}
	return "State"
}

// memberCollection detects a <Noun>Member companion family with a Get (to read)
// and an Update ... -Members (to replace the whole set), e.g. RoleGroupMember /
// DistributionGroupMember.
func memberCollection(noun string, byNoun map[string]map[string]spec.Cmdlet) *genframework.MemberCollection {
	mv, ok := byNoun[noun+"Member"]
	if !ok {
		return nil
	}
	get, hasGet := mv["Get"]
	upd, hasUpd := mv["Update"]
	if !hasGet || !hasUpd {
		return nil
	}
	if !paramSet(get)["Identity"] || !paramSet(upd)["Identity"] || !paramSet(upd)["Members"] {
		return nil
	}
	// New-<Noun> -Members creates the object with its members in one call. A
	// separate Update-<Noun>Member after New can fail (see adminSwitchParams)
	// and would then leave an object behind that is missing from state.
	createField := ""
	if firstParam("Members", byNoun[noun]["New"]).Kind() == spec.KindList {
		createField = "Members"
	}
	return &genframework.MemberCollection{
		TFName:         "members",
		Field:          "Members",
		Description:    fmt.Sprintf("Members of the %s, managed via %s.", noun, upd.Cmdlet),
		ReadMethod:     goName(get.Cmdlet),
		ReadParams:     goName(get.Cmdlet) + "Params",
		UpdateMethod:   goName(upd.Cmdlet),
		UpdateParams:   goName(upd.Cmdlet) + "Params",
		IdentityField:  "Identity",
		MembersField:   "Members",
		ReadKeys:       []string{"PrimarySmtpAddress", "Name", "Identity"},
		UpdateSwitches: adminSwitches(upd),
		CreateField:    createField,
	}
}

// op binds a write cmdlet (New, Set, Remove), with its adminSwitches.
func op(c spec.Cmdlet, identityField string) genframework.Op {
	o := readOp(c, identityField)
	o.Switches = adminSwitches(c)
	return o
}

// readOp binds a Get cmdlet. A read carries no switches: the engine sends none
// with it and rejects an op that declares them.
func readOp(c spec.Cmdlet, identityField string) genframework.Op {
	m := goName(c.Cmdlet)
	return genframework.Op{Method: m, Params: m + "Params", IdentityField: identityField}
}

// adminSwitchParams are switches that lift a check an administrator may lift,
// each with the provider helper (helpers.go) that recognises the error of the
// check. They are no setting of the object (skipParams keeps them out of the
// schema). A cmdlet that has one is first called without it, and only when the
// call fails with that error is it repeated, once, with the switch.
//
// BypassSecurityGroupManagerCheck: Exchange lets only a manager of a group
// (ManagedBy) change or remove it and replace its members. An app-only caller
// is never a manager, and a group it creates has an empty ManagedBy unless
// managed_by is configured, so without the switch Set-, Remove- and
// Update-<Noun>Member fail with OperationRequiresGroupManagerException on a
// group the provider itself created. The switch is not sent from the start
// because it needs a role of its own ("Security Group Creation and Membership";
// "Role Management" for the RoleGroup cmdlets): a caller who manages the group
// and holds only Recipient Management can run Set-DistributionGroup, but not
// with the switch.
var adminSwitchParams = []struct{ name, onError string }{
	{"BypassSecurityGroupManagerCheck", "isGroupManagerRequired"},
}

// adminSwitches returns the adminSwitchParams that c has.
func adminSwitches(c spec.Cmdlet) []genframework.Switch {
	var out []genframework.Switch
	for _, sw := range adminSwitchParams {
		if !paramSet(c)[sw.name] {
			continue
		}
		p := firstParam(sw.name, c)
		if k := p.Kind(); k != spec.KindSwitch && k != spec.KindBool {
			continue
		}
		out = append(out, genframework.Switch{Field: exportName(sw.name), Pointer: isPointer(p), OnError: sw.onError})
	}
	return out
}

// jsonObjectNouns are Get-only nouns (Get, no Set/New) that take an -Identity and
// are real objects (not reports/diagnostics/sub-collections): read-only lookups.
func jsonObjectNouns(byNoun map[string]map[string]spec.Cmdlet) []string {
	var out []string
	for noun, v := range byNoun {
		getc, hasGet := v["Get"]
		_, hasSet := v["Set"]
		_, hasNew := v["New"]
		if !hasGet || hasSet || hasNew {
			continue
		}
		if !paramSet(getc)["Identity"] {
			continue
		}
		if !isLookupObject(noun) {
			continue
		}
		out = append(out, noun)
	}
	sort.Strings(out)
	return out
}

// isLookupObject excludes report/aggregate, diagnostic/log and sub-collection
// nouns, which are not "look up one object by identity" data sources.
func isLookupObject(n string) bool {
	for _, p := range []string{"Report", "Snapshot", "Statistics", "Aggregate", "Detection", "Summary", "Recommendation", "Impact", "Diagnostic", "CrawlState", "Analysis"} {
		if strings.Contains(n, p) {
			return false
		}
	}
	if strings.Contains(n, "Member") {
		return false
	}
	for _, s := range []string{"Status", "Log", "Logs", "Links"} {
		if strings.HasSuffix(n, s) {
			return false
		}
	}
	return true
}

// buildJSONDataSource builds a raw-json data source for a read-only lookup noun.
func buildJSONDataSource(noun string, verbs map[string]spec.Cmdlet) genframework.Resource {
	getc := verbs["Get"]
	return genframework.Resource{
		Noun:           noun,
		TFName:         pascalToSnake(noun),
		Description:    fmt.Sprintf("Looks up a %s object via %s and exposes it as a json attribute.", noun, getc.Cmdlet),
		Read:           genframework.Op{Method: goName(getc.Cmdlet), Params: goName(getc.Cmdlet) + "Params", IdentityField: "Identity"},
		DataSourceOnly: true,
		RawJSON:        true,
		Plural:         true, // also expose a list-all data source
	}
}

// configNouns are the Get+Set nouns without a New verb — config objects managed
// in place rather than created/destroyed.
func configNouns(byNoun map[string]map[string]spec.Cmdlet) []string {
	var out []string
	for noun, v := range byNoun {
		_, hasNew := v["New"]
		_, hasGet := v["Get"]
		_, hasSet := v["Set"]
		if hasGet && hasSet && !hasNew {
			out = append(out, noun)
		}
	}
	sort.Strings(out)
	return out
}

// buildConfigResource maps a Get+Set noun into a config genframework.Resource.
func buildConfigResource(noun string, verbs map[string]spec.Cmdlet) (genframework.Resource, bool, string) {
	getc, hasGet := verbs["Get"]
	setc, hasSet := verbs["Set"]
	if !hasGet || !hasSet {
		return genframework.Resource{}, false, "not Get+Set"
	}
	// No Identity on Get => an org-wide singleton; otherwise a per-object config.
	singleton := !paramSet(getc)["Identity"]

	var names []string
	for n := range paramSet(setc) {
		names = append(names, n)
	}
	sort.Strings(names)

	var attrs []genframework.Attribute
	for _, name := range names {
		if skipParam(name) || name == "Identity" {
			continue
		}
		p := firstParam(name, setc)
		at := attrType(p)
		field := exportName(name)
		attrs = append(attrs, genframework.Attribute{
			TFName:       tfName(field),
			Field:        field,
			APIName:      field,
			Type:         at,
			Computed:     true, // settings: Optional + Computed
			Sensitive:    sensitive(name),
			Description:  describe(name, p),
			InCreate:     true,
			InUpdate:     true,
			Object:       p.Kind() == spec.KindAny,
			PointerParam: isPointer(p),
			Delta:        at == genframework.TypeStringSet && p.DeltaCapable(), // clear via Remove delta
		})
		readOverride(noun, name, &attrs[len(attrs)-1])
	}
	if len(attrs) == 0 {
		return genframework.Resource{}, false, "no mappable settings"
	}

	readID := ""
	if paramSet(getc)["Identity"] {
		readID = "Identity"
	}
	updID := ""
	if !singleton && paramSet(setc)["Identity"] {
		updID = "Identity"
	}
	return genframework.Resource{
		Noun:        noun,
		TFName:      pascalToSnake(noun),
		Description: fmt.Sprintf("Manages the %s configuration via %s.", noun, setc.Cmdlet),
		Attributes:  attrs,
		Read:        readOp(getc, readID),
		Update:      op(setc, updID),
		Config:      true,
		Singleton:   singleton,
		Plural:      !singleton, // list-all makes sense only for per-object configs
		SparseWrite: true,       // see sparseWrite
	}, true, ""
}

func exportNameOrEmpty(name string) string {
	if name == "" {
		return ""
	}
	return exportName(name)
}

// identityFieldFor picks a cmdlet's lookup-key parameter: prefer "Identity",
// then a <Noun>Id parameter, then a single unambiguous *Id parameter. Returns ""
// when the cmdlet has no usable key.
func identityFieldFor(c spec.Cmdlet, noun string) string {
	if paramSet(c)["Identity"] {
		return "Identity"
	}
	want := strings.ToLower(noun) + "id"
	var ids []string
	for _, p := range c.Parameters {
		ln := strings.ToLower(p.Name)
		if ln == want {
			return p.Name
		}
		if strings.HasSuffix(ln, "id") && !skipParam(p.Name) {
			ids = append(ids, p.Name)
		}
	}
	if len(ids) == 1 {
		return ids[0]
	}
	return ""
}

// attrType maps a parameter's binding kind (spec.Param.Kind, the same mapping
// go-exoscc's gen-go uses for the bindings) to a Terraform attribute type.
// System.Object parameters are refined from their docs-declared .NET type;
// whatever stays untyped (KindAny: Unlimited, ByteQuantifiedSize, enums,
// *IdParameter, ...) is exposed as a string.
func attrType(p spec.Param) genframework.AttrType {
	switch p.Kind() {
	case spec.KindSwitch, spec.KindBool:
		return genframework.TypeBool
	case spec.KindInt64:
		return genframework.TypeInt
	case spec.KindList:
		return genframework.TypeStringSet
	default: // KindString, KindAny
		return genframework.TypeString
	}
}

// isPointer reports whether the binding field is a pointer (*bool / *int64),
// so an explicit false / 0 is sendable and unset stays nil. Switches are *bool
// too: a configured false must go out as -Switch:$false, or a state switch such
// as -AllowBasicAuthSmtp could never be turned off again.
func isPointer(p spec.Param) bool {
	switch p.Kind() {
	case spec.KindSwitch, spec.KindBool, spec.KindInt64:
		return true
	}
	return false
}

func hasCreateAttr(attrs []genframework.Attribute) bool {
	for _, a := range attrs {
		if a.InCreate {
			return true
		}
	}
	return false
}

// operational / plumbing switches that are cmdlet controls, not resource state.
var skipParams = map[string]bool{
	"Force": true, "Confirm": true, "WhatIf": true, "Verbose": true, "Debug": true,
	"BypassSecurityGroupManagerCheck": true, "ProgressAction": true,
	"ErrorAction": true, "WarningAction": true, "InformationAction": true,
	"ErrorVariable": true, "WarningVariable": true, "InformationVariable": true,
	"OutVariable": true, "OutBuffer": true, "PipelineVariable": true,
	"DomainController": true, "IgnoreDefaultScope": true, "ResultSize": true,
}

func skipParam(name string) bool { return skipParams[name] }

// writeOnly reports whether p is a secret that Get-* never returns
// (SecureString or PSCredential), so a refresh must keep the configured value.
func writeOnly(p spec.Param) bool {
	for _, t := range []string{p.Type, p.DeclaredType} {
		switch strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(t, "System."), "Security.")) {
		case "securestring", "pscredential", "management.automation.pscredential":
			return true
		}
	}
	return false
}

func sensitive(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "password") || strings.Contains(l, "secret") || strings.Contains(l, "credential")
}

func describe(name string, p spec.Param) string {
	d := fmt.Sprintf("Maps to the -%s parameter.", name)
	if len(p.ValidateSet) > 0 {
		d += " Allowed values: " + strings.Join(p.ValidateSet, ", ") + "."
	}
	return d
}

// ---- catalog helpers ----

func paramSet(c spec.Cmdlet) map[string]bool {
	m := map[string]bool{}
	for _, p := range c.Parameters {
		m[p.Name] = true
	}
	return m
}

func firstParam(name string, cmds ...spec.Cmdlet) spec.Param {
	for _, c := range cmds {
		for _, p := range c.Parameters {
			if p.Name == name {
				return p
			}
		}
	}
	return spec.Param{Name: name}
}

const allParameterSets = "__AllParameterSets"

// mandatoryInEverySet reports whether c cannot run without the parameter name.
func mandatoryInEverySet(c spec.Cmdlet, name string) bool {
	p := firstParam(name, c)
	for _, set := range parameterSets(c) {
		if !mandatoryInSet(p, set) {
			return false
		}
	}
	return true
}

// parameterSets lists the named parameter sets of c, or __AllParameterSets when it has none.
func parameterSets(c spec.Cmdlet) []string {
	seen := map[string]bool{}
	for _, p := range c.Parameters {
		for _, s := range p.ParameterSets {
			if s.Name != allParameterSets {
				seen[s.Name] = true
			}
		}
	}
	if len(seen) == 0 {
		return []string{allParameterSets}
	}
	return unionKeys(seen, nil)
}

// mandatoryInSet reports whether p is mandatory in the parameter set named set.
func mandatoryInSet(p spec.Param, set string) bool {
	for _, s := range p.ParameterSets {
		if (s.Name == set || s.Name == allParameterSets) && s.Mandatory {
			return true
		}
	}
	return false
}

// switchConflicts pairs the attributes of mandatory New switches that share no parameter set.
func switchConflicts(c spec.Cmdlet, attrs []genframework.Attribute) [][2]string {
	tfNames := map[string]string{}
	for _, a := range attrs {
		tfNames[a.Field] = a.TFName
	}
	type selector struct {
		tfName string
		sets   map[string]bool
	}
	var sels []selector
	for _, p := range c.Parameters {
		n, ok := tfNames[exportName(p.Name)]
		if !ok || p.Kind() != spec.KindSwitch || !p.Mandatory() {
			continue
		}
		sets := map[string]bool{}
		for _, s := range p.ParameterSets {
			sets[s.Name] = true
		}
		if sets[allParameterSets] {
			continue
		}
		sels = append(sels, selector{n, sets})
	}
	sort.Slice(sels, func(i, j int) bool { return sels[i].tfName < sels[j].tfName })
	var pairs [][2]string
	for i := range sels {
		for j := i + 1; j < len(sels); j++ {
			if !overlaps(sels[i].sets, sels[j].sets) {
				pairs = append(pairs, [2]string{sels[i].tfName, sels[j].tfName})
			}
		}
	}
	return pairs
}

func overlaps(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// genValidators renders the ConfigValidators of resources whose New switches conflict.
func genValidators(conflicts map[string][][2]string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by gen-tf; DO NOT EDIT.\n\npackage provider\n")
	if len(conflicts) > 0 {
		b.WriteString("\nimport (\n\t\"context\"\n\n\t\"github.com/hashicorp/terraform-plugin-framework/resource\"\n)\n")
	}
	nouns := make(map[string]bool, len(conflicts))
	for n := range conflicts {
		nouns[n] = true
	}
	for _, noun := range unionKeys(nouns, nil) {
		recv := strings.ToLower(noun[:1]) + noun[1:] + "Resource"
		fmt.Fprintf(&b, "\nvar _ resource.ResourceWithConfigValidators = &%s{}\n", recv)
		fmt.Fprintf(&b, "\nfunc (r *%s) ConfigValidators(context.Context) []resource.ConfigValidator {\n", recv)
		b.WriteString("\treturn []resource.ConfigValidator{conflictingSwitches{\n")
		for _, p := range conflicts[noun] {
			fmt.Fprintf(&b, "\t\t{%q, %q},\n", p[0], p[1])
		}
		b.WriteString("\t}}\n}\n")
	}
	return format.Source(b.Bytes())
}

// recipientTypeDetails maps each New-Mailbox type switch to the
// RecipientTypeDetails value Get-Mailbox reports for a mailbox created with it.
var recipientTypeDetails = map[string]string{
	"Discovery":    "DiscoveryMailbox",
	"Equipment":    "EquipmentMailbox",
	"PublicFolder": "PublicFolderMailbox",
	"Room":         "RoomMailbox",
	"Shared":       "SharedMailbox",
}

// mailboxTypes maps RecipientTypeDetails to the Set-Mailbox -Type value that
// converts a mailbox to it in place.
var mailboxTypes = map[string]string{
	"EquipmentMailbox": "Equipment",
	"RoomMailbox":      "Room",
	"SharedMailbox":    "Shared",
	"UserMailbox":      "Regular",
}

// readAliases maps, per noun, a New-/Set- parameter to the differently named
// property Get-<Noun> returns its value in. Without an alias the read looks up
// the parameter name, reads an empty value and, for a Replace attribute, plans
// a replacement on every refresh (e.g. DKIM -DomainName, returned as Domain).
var readAliases = map[string]map[string]string{
	"DkimSigningConfig": {
		"DomainName": "Domain",
		// ponytail: Selector1 only. After Rotate-DkimSigningConfig -KeySize the
		// selectors can differ; read the larger of both if that bites.
		"KeySize": "Selector1KeySize",
	},
	// Get-ManagementScope returns the filter as RecipientFilter.
	"ManagementScope": {
		"RecipientRestrictionFilter": "RecipientFilter",
	},
}

// writeOnlyParams lists, per noun, parameters Get-<Noun> does not return at
// all (action switches). They are WriteOnly: the read keeps the configured or
// state value instead of storing a zero value.
var writeOnlyParams = map[string]map[string]bool{
	"DkimSigningConfig": {"PublishTxtRecords": true},
	// -CopyOwnerToMember acts once at creation (it adds the owners as members);
	// it is no property of the group, so it read back as false and forced
	// replacement on every plan (#58).
	//
	// -Notes and -OrganizationalUnit are New-only too and forced replacement the
	// same way: Get-DistributionGroup has no Notes (only Get-Group returns it),
	// and it returns OrganizationalUnit with the hosting forest's prefix
	// ("<forest>/Microsoft Exchange Hosted Organizations/<tenant>"), so a
	// configured value never compared equal.
	//
	// -ManagedBy is returned as recipient names (for cloud users often their
	// Entra object id), not as configured (e.g. UPNs), so every plan showed an
	// in-place update that never converged.
	"DistributionGroup": {"CopyOwnerToMember": true, "Notes": true, "OrganizationalUnit": true, "ManagedBy": true},
	// New-UnifiedGroup parameters that are New-only (each forces replacement)
	// and that Get-UnifiedGroup does not return as configured, so a plan after
	// the create replaced the group (#62):
	// - Owner: no Owner property. Under app-only auth it is required.
	// - Members: no Members property (only Get-UnifiedGroupLinks has them).
	// - ManagedBy: returned as recipient names, not as configured (e.g. UPNs).
	// - Name: returned as "<display name>_<Entra object id>".
	// - DL migration and creation switches: no property at all.
	"UnifiedGroup": {
		"Owner": true, "Members": true, "ManagedBy": true, "Name": true,
		"DlIdentity": true, "ConvertClosedDlToPrivateGroup": true, "DeleteDlAfterMigration": true,
		"ExecutingUser": true, "ExoErrorAsWarning": true, "SuppressWarmupMessage": true,
	},
}

// dataSourceReadsParams are writeOnlyParams that Get-<Noun> does return, only
// not in the configured form. The resource keeps the configured value (as for
// any WriteOnly attribute), while the data sources still read the API value
// (genframework DataSourceReads), so they keep returning it.
var dataSourceReadsParams = map[string]map[string]bool{
	// OrganizationalUnit: "<forest>/Microsoft Exchange Hosted Organizations/<tenant>";
	// ManagedBy: recipient names.
	"DistributionGroup": {"OrganizationalUnit": true, "ManagedBy": true},
	// Name: "<display name>_<Entra object id>"; ManagedBy: recipient names.
	"UnifiedGroup": {"Name": true, "ManagedBy": true},
}

// stateRead reads an attribute from another property (genframework StateField):
// a string through the value map values (StateMap), a bool as true when the
// property equals value (StateValue).
type stateRead struct {
	field  string
	values map[string]string
	value  string
}

// stateMaps lists, per noun, parameters Get-<Noun> does not return under their
// own name but encodes in another property. Unmapped string values read as "".
var stateMaps = map[string]map[string]stateRead{
	// Get-DistributionGroup returns no Type: the kind of group is in
	// RecipientTypeDetails. Reading Type gave null, and as -Type is New-only,
	// every plan replaced the group (#58). A room list is a distribution group.
	"DistributionGroup": {
		"Type": {field: "RecipientTypeDetails", values: map[string]string{
			"MailUniversalSecurityGroup":     "Security",
			"MailUniversalDistributionGroup": "Distribution",
			"RoomList":                       "Distribution",
		}},
		// Get-DistributionGroup has no RoomList either: it read back false, and
		// every plan showed an in-place update to true that never converged.
		"RoomList": {field: "RecipientTypeDetails", value: "RoomList"},
	},
}

// readOverride applies readAliases, writeOnlyParams (with dataSourceReadsParams)
// and stateMaps to the attribute built for param name of noun.
func readOverride(noun, name string, a *genframework.Attribute) {
	if api, ok := readAliases[noun][name]; ok {
		a.APIName = api
	}
	if writeOnlyParams[noun][name] {
		a.WriteOnly = true
		a.DataSourceReads = dataSourceReadsParams[noun][name]
	}
	if m, ok := stateMaps[noun][name]; ok {
		a.StateField, a.StateMap, a.StateValue = m.field, m.values, m.value
	}
}

// mailboxTypeSettleReads is the number of consecutive reads that must show the
// new RecipientTypeDetails after Set-Mailbox -Type. Reads hit different domain
// controllers and flip between the old and the new type for up to about 20 s
// after a conversion; the default of two matching reads accepted a value the
// next plan could still read as old (#51). Four reads, about 12 s of stable
// reads, rode out every conversion that was probed. It applies wherever the
// provider sends -Type: in Update, and in the follow-up Set-Mailbox of Create.
const mailboxTypeSettleReads = 4

// mailboxType reads the exo_mailbox type switches and -Type from
// RecipientTypeDetails, since Get-Mailbox returns no Shared, Room, ... or Type
// property. Changing a type switch would replace the mailbox and delete its
// content, so it fails the plan instead and points to type where Set-Mailbox
// can convert the mailbox in place.
func mailboxType(noun, name string, selector bool, a *genframework.Attribute) {
	if noun != "Mailbox" {
		return
	}
	if name == "Type" {
		a.StateField, a.StateMap = "RecipientTypeDetails", mailboxTypes
		a.SettleReads = mailboxTypeSettleReads
		return
	}
	details, ok := recipientTypeDetails[name]
	if !ok || !selector {
		return
	}
	a.StateField, a.StateValue = "RecipientTypeDetails", details
	a.ChangesWith = []string{"type"} // Set-Mailbox -Type changes what the switch reads back
	a.ChangeError = fmt.Sprintf("Changing %s on an existing mailbox would replace it (Remove-Mailbox + New-Mailbox) and delete its content. ", a.TFName)
	if t, ok := mailboxTypes[details]; ok {
		a.ChangeError += fmt.Sprintf("To convert it in place, set type = %q (or Regular, Room, Equipment, Shared) and remove %s from the configuration. ", t, a.TFName)
	} else {
		a.ChangeError += "This mailbox type cannot be converted in place. "
	}
	a.ChangeError += "To re-create the mailbox, destroy it first, then apply again."
}

func mandatoryIn(c spec.Cmdlet, name string) bool {
	for _, p := range c.Parameters {
		if p.Name == name {
			return p.Mandatory()
		}
	}
	return false
}

func unionKeys(a, b map[string]bool) []string {
	seen := map[string]bool{}
	var out []string
	for k := range a {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for k := range b {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ---- name/type mapping (mirrors go-exoscc/cmd/gen-go) ----

func goName(cmdlet string) string {
	parts := strings.FieldsFunc(cmdlet, func(r rune) bool { return r == '-' || r == '_' })
	var sb strings.Builder
	for _, p := range parts {
		sb.WriteString(exportName(p))
	}
	return sb.String()
}

func exportName(s string) string {
	s = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, s)
	if s == "" {
		return "X"
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "N" + s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// reservedNames are attribute names a generated resource may not reuse: the
// Terraform root reserved names, plus "id"/"identity" which every resource
// already declares as computed attributes.
var reservedNames = map[string]bool{
	"alias": true, "count": true, "depends_on": true, "for_each": true,
	"lifecycle": true, "provider": true, "provisioner": true, "connection": true,
	"id": true, "identity": true,
}

// tfName is the snake_case attribute name for a field, with a trailing
// underscore appended when it would collide with a reserved Terraform name (the
// Go field / API name is unchanged, so the -Parameter mapping is preserved).
func tfName(field string) string {
	n := pascalToSnake(field)
	if reservedNames[n] {
		n += "_"
	}
	return n
}

// pascalToSnake turns "DisplayName" into "display_name", keeping runs of
// uppercase letters together ("OWAEnabled" -> "owa_enabled").
func pascalToSnake(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		isUpper := r >= 'A' && r <= 'Z'
		if isUpper && i > 0 {
			prev := runes[i-1]
			prevLower := prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9'
			nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
			if prevLower || nextLower {
				b.WriteByte('_')
			}
		}
		if isUpper {
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen-tf:", err)
		os.Exit(1)
	}
}
