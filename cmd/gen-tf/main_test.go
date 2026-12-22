package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/terraprovider/go-exoscc/spec"
	"github.com/terraprovider/tf-msadmin/genframework"
)

func sets(names ...string) []spec.ParamSet {
	out := make([]spec.ParamSet, 0, len(names))
	for _, n := range names {
		mandatory := n[len(n)-1] == '*'
		if mandatory {
			n = n[:len(n)-1]
		}
		out = append(out, spec.ParamSet{Name: n, Mandatory: mandatory})
	}
	return out
}

// newMailbox is a trimmed New-Mailbox with two type switches in their own parameter sets.
var newMailbox = spec.Cmdlet{Cmdlet: "New-Mailbox", Parameters: []spec.Param{
	{Name: "Name", Type: "System.String", ParameterSets: sets("__AllParameterSets*")},
	{Name: "Alias", Type: "System.String", ParameterSets: sets("__AllParameterSets")},
	{Name: "Shared", IsSwitch: true, ParameterSets: sets("Shared*")},
	{Name: "Room", IsSwitch: true, ParameterSets: sets("Room*", "EnableRoomMailboxAccount*")},
	{Name: "Password", Type: "System.Security.SecureString", ParameterSets: sets("User*", "Room", "Shared")},
	{Name: "Archive", IsSwitch: true, ParameterSets: sets("__AllParameterSets")},
	{Name: "Remote", IsSwitch: true, ParameterSets: sets("User*", "Room*")},
}}

func TestMandatoryInEverySet(t *testing.T) {
	cases := map[string]bool{"Name": true, "Alias": false, "Shared": false, "Room": false, "Password": false}
	for name, want := range cases {
		if got := mandatoryInEverySet(newMailbox, name); got != want {
			t.Errorf("mandatoryInEverySet(%s) = %v, want %v", name, got, want)
		}
	}
	single := spec.Cmdlet{Parameters: []spec.Param{
		{Name: "Name", ParameterSets: sets("__AllParameterSets*")},
		{Name: "Other", ParameterSets: sets("__AllParameterSets")},
	}}
	if !mandatoryInEverySet(single, "Name") || mandatoryInEverySet(single, "Other") {
		t.Error("a cmdlet without named sets should require only its mandatory parameters")
	}
}

func TestSwitchConflicts(t *testing.T) {
	attrs := []genframework.Attribute{
		{Field: "Shared", TFName: "shared"},
		{Field: "Room", TFName: "room"},
		{Field: "Archive", TFName: "archive"},
		{Field: "Remote", TFName: "remote"},
	}
	got := switchConflicts(newMailbox, attrs)
	want := [][2]string{{"remote", "shared"}, {"room", "shared"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("switchConflicts = %v, want %v", got, want)
	}
}

func TestGenValidators(t *testing.T) {
	src, err := genValidators(map[string][][2]string{"CASMailbox": {{"a", "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"func (r *cASMailboxResource) ConfigValidators(", `{"a", "b"},`} {
		if !strings.Contains(string(src), want) {
			t.Errorf("generated validators lack %q:\n%s", want, src)
		}
	}
	if _, err := genValidators(nil); err != nil {
		t.Errorf("empty validators: %v", err)
	}
}

func TestMailboxType(t *testing.T) {
	shared := genframework.Attribute{TFName: "shared"}
	mailboxType("Mailbox", "Shared", true, &shared)
	if shared.StateField != "RecipientTypeDetails" || shared.StateValue != "SharedMailbox" {
		t.Errorf("shared reads %s == %s", shared.StateField, shared.StateValue)
	}
	if len(shared.ChangesWith) != 1 || shared.ChangesWith[0] != "type" {
		t.Errorf("shared changes with %v, want [type]", shared.ChangesWith)
	}
	if !strings.Contains(shared.ChangeError, `set type = "Shared"`) {
		t.Errorf("shared change error does not point to type: %s", shared.ChangeError)
	}

	discovery := genframework.Attribute{TFName: "discovery"}
	mailboxType("Mailbox", "Discovery", true, &discovery)
	if discovery.StateValue != "DiscoveryMailbox" || !strings.Contains(discovery.ChangeError, "cannot be converted in place") {
		t.Errorf("discovery = %+v", discovery)
	}

	typ := genframework.Attribute{TFName: "type"}
	mailboxType("Mailbox", "Type", false, &typ)
	if typ.StateField != "RecipientTypeDetails" || typ.StateMap["SharedMailbox"] != "Shared" || typ.StateMap["UserMailbox"] != "Regular" {
		t.Errorf("type = %+v", typ)
	}
	// The type flaps after a conversion (#51), so its wait needs more reads.
	if typ.SettleReads != 4 {
		t.Errorf("type SettleReads = %d, want 4", typ.SettleReads)
	}
	if discovery.SettleReads != 0 {
		t.Errorf("only -Type settles, got %d on a type switch", discovery.SettleReads)
	}

	for _, c := range []struct {
		noun, name string
		selector   bool
	}{{"Mailbox", "Migration", true}, {"Mailbox", "Shared", false}, {"MailUser", "Shared", true}, {"MailUser", "Type", false}} {
		a := genframework.Attribute{TFName: "x"}
		mailboxType(c.noun, c.name, c.selector, &a)
		if a.StateField != "" || a.ChangeError != "" {
			t.Errorf("%s %s selector=%v changed the attribute: %+v", c.noun, c.name, c.selector, a)
		}
	}
}

func TestWriteOnly(t *testing.T) {
	cases := []struct {
		p    spec.Param
		want bool
	}{
		{spec.Param{Name: "Password", Type: "securestring"}, true},
		{spec.Param{Name: "RemoteCredential", Type: "pscredential"}, true},
		{spec.Param{Name: "Credentials", Type: "System.Object", DeclaredType: "System.Management.Automation.PSCredential"}, true},
		{spec.Param{Name: "OAuthCode", Type: "System.Security.SecureString"}, true},
		{spec.Param{Name: "MinPasswordLength", Type: "System.Object"}, false},
		{spec.Param{Name: "AllowSimplePassword", Type: "bool"}, false},
		{spec.Param{Name: "AppSecretKeyVaultUrl", Type: "string"}, false},
	}
	for _, c := range cases {
		if got := writeOnly(c.p); got != c.want {
			t.Errorf("writeOnly(%s %s/%s) = %v, want %v", c.p.Name, c.p.Type, c.p.DeclaredType, got, c.want)
		}
	}
}

// bypass is the switch Exchange has on the cmdlets that change a group.
var bypass = spec.Param{Name: "BypassSecurityGroupManagerCheck", IsSwitch: true}

func TestAdminSwitches(t *testing.T) {
	// Conditional: sent only after the error the helper recognises.
	want := []genframework.Switch{{Field: "BypassSecurityGroupManagerCheck", Pointer: true, OnError: "isGroupManagerRequired"}}
	set := spec.Cmdlet{Cmdlet: "Set-DistributionGroup", Parameters: []spec.Param{
		{Name: "Identity", Type: "System.Object"}, {Name: "Notes", Type: "System.String"}, bypass,
	}}
	if got := adminSwitches(set); !reflect.DeepEqual(got, want) {
		t.Errorf("adminSwitches(Set-DistributionGroup) = %v, want %v", got, want)
	}
	// The op of a write carries them.
	if got := op(set, "Identity").Switches; !reflect.DeepEqual(got, want) {
		t.Errorf("op(Set-DistributionGroup).Switches = %v, want %v", got, want)
	}
	// A read carries none, also when the Get cmdlet has the parameter: the
	// engine rejects switches on a read.
	get := spec.Cmdlet{Cmdlet: "Get-DistributionGroup", Parameters: []spec.Param{{Name: "Identity", Type: "System.Object"}, bypass}}
	if got := readOp(get, "Identity"); got.Switches != nil || got.Method != "GetDistributionGroup" || got.Params != "GetDistributionGroupParams" || got.IdentityField != "Identity" {
		t.Errorf("readOp(Get-DistributionGroup) = %+v, want the binding without switches", got)
	}
	if got := adminSwitches(newMailbox); got != nil {
		t.Errorf("adminSwitches(New-Mailbox) = %v, want none", got)
	}
	// The switch stays out of the schema: it is no setting of the object.
	if !skipParam(bypass.Name) {
		t.Errorf("%s would become a resource attribute", bypass.Name)
	}
}

func TestMemberCollectionCreateField(t *testing.T) {
	identity := spec.Param{Name: "Identity", Type: "System.Object"}
	memberCmdlets := func(noun string) map[string]spec.Cmdlet {
		return map[string]spec.Cmdlet{
			"Get": {Cmdlet: "Get-" + noun + "Member", Parameters: []spec.Param{identity}},
			"Update": {Cmdlet: "Update-" + noun + "Member", Parameters: []spec.Param{
				identity, {Name: "Members", Type: "System.Object", DeclaredType: "MultiValuedProperty"}, bypass,
			}},
		}
	}
	byNoun := map[string]map[string]spec.Cmdlet{
		// New takes the members: they go in with the create.
		"DistributionGroup": {"New": {Cmdlet: "New-DistributionGroup", Parameters: []spec.Param{
			{Name: "Name", Type: "System.String"}, {Name: "Members", Type: "System.Object", DeclaredType: "MultiValuedProperty"},
		}}},
		"DistributionGroupMember": memberCmdlets("DistributionGroup"),
		// New takes no members: they are set after the create, as before.
		"Example":       {"New": {Cmdlet: "New-Example", Parameters: []spec.Param{{Name: "Name", Type: "System.String"}}}},
		"ExampleMember": memberCmdlets("Example"),
	}
	wantSwitches := []genframework.Switch{{Field: "BypassSecurityGroupManagerCheck", Pointer: true, OnError: "isGroupManagerRequired"}}

	dg := memberCollection("DistributionGroup", byNoun)
	if dg == nil || dg.CreateField != "Members" {
		t.Fatalf("DistributionGroup members = %+v, want CreateField Members", dg)
	}
	if !reflect.DeepEqual(dg.UpdateSwitches, wantSwitches) {
		t.Errorf("DistributionGroup UpdateSwitches = %v, want %v", dg.UpdateSwitches, wantSwitches)
	}
	ex := memberCollection("Example", byNoun)
	if ex == nil || ex.CreateField != "" {
		t.Fatalf("Example members = %+v, want no CreateField", ex)
	}
	if !reflect.DeepEqual(ex.UpdateSwitches, wantSwitches) {
		t.Errorf("Example UpdateSwitches = %v, want %v", ex.UpdateSwitches, wantSwitches)
	}
}

// TestCreateFollowUpExclusions checks createFollowUpExclusions against the
// catalog: an excluded noun has no follow-up, an excluded parameter is a
// Set-only attribute of its resource that stays out of the follow-up, every
// other Set-only attribute stays in, and no entry is stale.
func TestCreateFollowUpExclusions(t *testing.T) {
	cat, err := spec.EXO()
	if err != nil {
		t.Fatal(err)
	}
	byNoun := cat.ByNoun()
	for noun, params := range createFollowUpExclusions {
		r, ok, reason := buildResource(noun, byNoun[noun], byNoun)
		if !ok {
			t.Errorf("%s: no resource is generated (%s), so its exclusions are stale", noun, reason)
			continue
		}
		setOnly := map[string]genframework.Attribute{}
		for _, a := range r.Attributes {
			if a.InUpdate && !a.InCreate {
				setOnly[a.Field] = a
			}
		}
		if len(setOnly) == 0 {
			t.Errorf("%s: no Set-only attribute, so its exclusions are stale", noun)
		}
		for param, reason := range params {
			if reason == "" {
				t.Errorf("%s %s: an exclusion needs a reason", noun, param)
			}
		}
		if _, whole := params[wholeNoun]; whole {
			if r.SetAfterCreate || len(params) != 1 {
				t.Errorf("%s: an excluded noun must have no follow-up and no entries per parameter", noun)
			}
			continue
		}
		if !r.SetAfterCreate {
			t.Errorf("%s: only some parameters are excluded, the follow-up must stay on", noun)
		}
		for param := range params {
			a, found := setOnly[exportName(param)]
			if !found {
				t.Errorf("%s -%s: not a Set-only attribute of the resource, so the exclusion is stale", noun, param)
			} else if !a.SkipSetAfterCreate {
				t.Errorf("%s -%s: not kept out of the follow-up", noun, param)
			}
		}
		for field, a := range setOnly {
			if excluded := params[field] != ""; a.SkipSetAfterCreate != excluded {
				t.Errorf("%s %s: SkipSetAfterCreate = %v, want %v", noun, field, a.SkipSetAfterCreate, excluded)
			}
		}
	}

	// The cases the table exists for.
	for noun, wantSkipped := range map[string][]string{
		"RetentionPolicyTag":    {"Mailbox", "OptionalInMailbox"},
		"MailboxRestoreRequest": {"RehomeRequest"},
		"ReportSchedule":        {"ScheduleID"},
	} {
		r, _, _ := buildResource(noun, byNoun[noun], byNoun)
		var got []string
		for _, a := range r.Attributes {
			if a.SkipSetAfterCreate {
				got = append(got, a.Field)
			}
		}
		if !reflect.DeepEqual(got, wantSkipped) {
			t.Errorf("%s: attributes kept out of the follow-up = %v, want %v", noun, got, wantSkipped)
		}
	}
	if r, _, _ := buildResource("MigrationBatch", byNoun["MigrationBatch"], byNoun); r.SetAfterCreate {
		t.Error("MigrationBatch must have no create follow-up")
	}
	// A noun the table does not name keeps the follow-up for everything.
	r, _, _ := buildResource("Mailbox", byNoun["Mailbox"], byNoun)
	if !r.SetAfterCreate {
		t.Error("Mailbox must have the create follow-up")
	}
	for _, a := range r.Attributes {
		if a.SkipSetAfterCreate {
			t.Errorf("Mailbox %s is kept out of the follow-up without an exclusion", a.Field)
		}
	}
}

// #58: Get-DistributionGroup returns neither Type nor CopyOwnerToMember, and
// both force replacement, so a plain read replaced the group on every plan.
func TestReadOverrideDistributionGroup(t *testing.T) {
	var typ genframework.Attribute
	readOverride("DistributionGroup", "Type", &typ)
	if typ.StateField != "RecipientTypeDetails" || typ.WriteOnly {
		t.Fatalf("Type: StateField=%q WriteOnly=%v, want read from RecipientTypeDetails", typ.StateField, typ.WriteOnly)
	}
	for details, want := range map[string]string{
		"MailUniversalSecurityGroup":     "Security",
		"MailUniversalDistributionGroup": "Distribution",
		"RoomList":                       "Distribution",
	} {
		if got := typ.StateMap[details]; got != want {
			t.Errorf("Type from %s = %q, want %q", details, got, want)
		}
	}
	var roomList genframework.Attribute
	readOverride("DistributionGroup", "RoomList", &roomList)
	if roomList.StateField != "RecipientTypeDetails" || roomList.StateValue != "RoomList" {
		t.Errorf("RoomList: StateField=%q StateValue=%q, want true for RecipientTypeDetails RoomList", roomList.StateField, roomList.StateValue)
	}
	// New-only, never returned as configured: each forced replacement.
	for _, name := range []string{"CopyOwnerToMember", "Notes", "OrganizationalUnit"} {
		var a genframework.Attribute
		readOverride("DistributionGroup", name, &a)
		if !a.WriteOnly {
			t.Errorf("DistributionGroup %s is not WriteOnly: its read would force replacement", name)
		}
	}
	var ou genframework.Attribute
	readOverride("DistributionGroup", "OrganizationalUnit", &ou)
	if !ou.WriteOnly || !ou.DataSourceReads {
		t.Errorf("OrganizationalUnit: WriteOnly=%v DataSourceReads=%v, want both: the data sources still return it", ou.WriteOnly, ou.DataSourceReads)
	}
	var mb genframework.Attribute
	readOverride("DistributionGroup", "ManagedBy", &mb)
	if !mb.WriteOnly || !mb.DataSourceReads {
		t.Errorf("ManagedBy: WriteOnly=%v DataSourceReads=%v, want both: it reads back as recipient names, not as configured", mb.WriteOnly, mb.DataSourceReads)
	}
	// Other nouns keep their plain read.
	var other genframework.Attribute
	readOverride("DynamicDistributionGroup", "Type", &other)
	if other.StateField != "" || other.WriteOnly {
		t.Errorf("DynamicDistributionGroup Type got an override: %+v", other)
	}
}

// #62: New-only UnifiedGroup parameters that Get-UnifiedGroup does not return
// as configured: a plain read replaced the group on every plan.
func TestReadOverrideUnifiedGroup(t *testing.T) {
	for _, name := range []string{"Owner", "Members", "ManagedBy", "Name", "DlIdentity", "ConvertClosedDlToPrivateGroup", "DeleteDlAfterMigration", "ExecutingUser", "ExoErrorAsWarning", "SuppressWarmupMessage"} {
		var a genframework.Attribute
		readOverride("UnifiedGroup", name, &a)
		if !a.WriteOnly {
			t.Errorf("UnifiedGroup %s is not WriteOnly: its read would force replacement", name)
		}
		if want := name == "Name" || name == "ManagedBy"; a.DataSourceReads != want {
			t.Errorf("UnifiedGroup %s: DataSourceReads=%v, want %v", name, a.DataSourceReads, want)
		}
	}
	// Returned as configured: keeps its plain read.
	var hidden genframework.Attribute
	readOverride("UnifiedGroup", "HiddenGroupMembershipEnabled", &hidden)
	if hidden.WriteOnly {
		t.Error("UnifiedGroup HiddenGroupMembershipEnabled became WriteOnly")
	}
}
