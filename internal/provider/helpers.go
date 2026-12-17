package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/terraprovider/go-exoscc/adminapi"
)

// toJSON encodes a read-back object as a compact JSON string for a raw-json data
// source; decode it in configuration with jsondecode().
func toJSON(m map[string]any) string {
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// toStringSlice converts a types.Set of strings to []string.
func toStringSlice(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	if s.IsNull() || s.IsUnknown() {
		return nil
	}
	var out []string
	diags.Append(s.ElementsAs(ctx, &out, false)...)
	return out
}

// stringSetValue builds a types.Set from a []string (empty, non-null when vals is nil).
func stringSetValue(ctx context.Context, vals []string) types.Set {
	if vals == nil {
		vals = []string{}
	}
	set, d := types.SetValueFrom(ctx, types.StringType, vals)
	if d.HasError() {
		return types.SetValueMust(types.StringType, nil)
	}
	return set
}

// firstObject returns the first object of a cmdlet result, or nil when there
// is none. An empty object counts as none: some Get-* cmdlets (e.g.
// Get-DkimSigningConfig) answer an unknown -Identity with HTTP 200, a
// "couldn't be found" warning and value [{}] instead of a 404. A real object
// always carries at least Identity or Guid.
func firstObject(v []map[string]any) map[string]any {
	if len(v) == 0 || len(v[0]) == 0 {
		return nil
	}
	return v[0]
}

// getString returns the value under key as the string a string-typed
// attribute stores. The Admin API returns PowerShell booleans as JSON
// booleans, numbers as JSON numbers and multivalued parameters as arrays;
// treating any of those as "" makes Read never match the configured value
// and yields a perpetual diff (e.g. ExternalInOutlook.Enabled).
func getString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return coerceString(v)
}

func coerceString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			if s := coerceString(e); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ",")
	default:
		return ""
	}
}

func getBool(m map[string]any, key string) bool {
	if v, ok := m[key]; ok && v != nil {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// getStateBool reads a bool that the object reports as a state string, e.g. a
// rule's State ("Enabled"/"Disabled"). Objects without that property (journal
// rules report a bool Enabled instead) fall back to getBool(m, boolKey).
func getStateBool(m map[string]any, stateKey, boolKey string) bool {
	if v, ok := m[stateKey]; ok && v != nil {
		if s, ok := v.(string); ok {
			return strings.EqualFold(s, "Enabled")
		}
	}
	return getBool(m, boolKey)
}

// conflictingSwitches rejects a configuration that sets both switches of a pair to true.
type conflictingSwitches [][2]string

func (v conflictingSwitches) Description(context.Context) string {
	return "switches that select different parameter sets cannot both be true"
}

func (v conflictingSwitches) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v conflictingSwitches) ValidateResource(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	for _, pair := range v {
		if switchOn(ctx, req.Config, pair[0], &resp.Diagnostics) && switchOn(ctx, req.Config, pair[1], &resp.Diagnostics) {
			resp.Diagnostics.AddAttributeError(path.Root(pair[1]), "Conflicting switches",
				fmt.Sprintf("%s and %s select different parameter sets; set at most one of them to true.", pair[0], pair[1]))
		}
	}
}

func switchOn(ctx context.Context, cfg tfsdk.Config, name string, diags *diag.Diagnostics) bool {
	var b types.Bool
	diags.Append(cfg.GetAttribute(ctx, path.Root(name), &b)...)
	return !b.IsNull() && !b.IsUnknown() && b.ValueBool()
}

// getStringSlice returns a multi-value property as a slice. Empty entries are
// dropped (the Admin API returns an empty list as [""], which would otherwise
// read back as a one-element set and diff against []), and a scalar string is
// treated as a one-element list.
func getStringSlice(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	var arr []any
	switch t := v.(type) {
	case []any:
		arr = t
	case string:
		arr = []any{t}
	default:
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s := coerceString(e); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// isNotFound reports whether the error indicates the object no longer exists
// (so the resource should be dropped from state on Read).
func isNotFound(err error) bool {
	var ae *adminapi.APIError
	if errors.As(err, &ae) {
		msg := strings.ToLower(ae.Message)
		// A missing referenced object (for example the delegate named by
		// -GrantSendOnBehalfTo) is not the object the call addresses: retrying
		// cannot make it appear, and the addressed resource is still there.
		if strings.Contains(msg, "couldn't find object") {
			return false
		}
		if ae.Status == 404 {
			return true
		}
		return strings.Contains(msg, "couldn't be found") ||
			strings.Contains(msg, "not found") ||
			strings.Contains(msg, "managementobjectnotfound") ||
			strings.Contains(msg, "wasn't found")
	}
	return false
}

// isGroupManagerRequired reports whether Exchange refused a call because the
// caller is no manager of the group (ManagedBy). The generated code answers it
// by repeating the call with -BypassSecurityGroupManagerCheck (see
// adminSwitchParams in cmd/gen-tf). Exchange reports it in two forms:
// OperationRequiresGroupManagerException, and for an app-only caller on some
// Set-DistributionGroup changes (e.g. -ManagedBy) a RecipientTaskException
// whose message names the switch ("The executing user is not in the current
// organization. You can specify "BypassSecurityGroupManagerCheck" ...").
func isGroupManagerRequired(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "bypasssecuritygroupmanagercheck") {
		return true
	}
	var ae *adminapi.APIError
	if errors.As(err, &ae) && ae.Type != "" {
		return strings.HasSuffix(ae.Type, "OperationRequiresGroupManagerException")
	}
	return strings.Contains(msg, "operationrequiresgroupmanagerexception") ||
		strings.Contains(msg, "can only be performed by a manager of the group")
}

// getInt returns the value under key as the int64 an int-typed attribute
// stores. The Admin API decodes numbers as float64 (or json.Number) and
// occasionally renders them as strings; anything else reads as 0.
func getInt(m map[string]any, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch t := v.(type) {
	case float64:
		return int64(t)
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			return 0
		}
		return n
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0
		}
		return n
	case bool:
		if t {
			return 1
		}
	}
	return 0
}

// objectParam converts an untyped (System.Object) attribute's configured string
// for a write. A value that looks like JSON (starts with '[' or '{') is sent as
// the decoded structure; anything else as the plain string.
func objectParam(s string) any {
	t := strings.TrimSpace(s)
	if len(t) > 0 && (t[0] == '[' || t[0] == '{') {
		var v any
		if json.Unmarshal([]byte(t), &v) == nil {
			return v
		}
	}
	return s
}

// getObjectJSON reads an untyped (System.Object) attribute back as a string:
// strings as-is, any other value (number, bool, object, array) as compact JSON,
// so it round-trips against a literal or jsonencode() config.
func getObjectJSON(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// listRemoveDelta builds the Remove delta that clears a multi-value property:
// the Admin API ignores an empty list, like -AllowList @() in PowerShell, and
// needs -AllowList @{Remove=...} instead.
func listRemoveDelta(v []string) *adminapi.StringDelta {
	return &adminapi.StringDelta{Remove: v}
}
