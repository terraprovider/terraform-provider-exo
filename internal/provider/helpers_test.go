package provider

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/terraprovider/go-exoscc/adminapi"
)

// groupManagerErrorText is the error of an app-only Set-DistributionGroup
// without -BypassSecurityGroupManagerCheck, verbatim from a provider run.
const groupManagerErrorText = "adminapi: You don't have sufficient permissions. This operation can only be performed by a manager of the group. (Microsoft.Exchange.Configuration.Tasks.OperationRequiresGroupManagerException, http 400)"

func TestIsGroupManagerRequired(t *testing.T) {
	const message = "You don't have sufficient permissions. This operation can only be performed by a manager of the group."
	typed := &adminapi.APIError{Status: 400, Code: "BadRequest", Type: "Microsoft.Exchange.Configuration.Tasks.OperationRequiresGroupManagerException", Message: message}
	if typed.Error() != groupManagerErrorText {
		t.Fatalf("the test error reads %q, want the verbatim %q", typed.Error(), groupManagerErrorText)
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"the manager error", typed, true},
		{"wrapped", fmt.Errorf("Set-DistributionGroup: %w", typed), true},
		{"without an exception type, by its message", &adminapi.APIError{Status: 400, Code: "BadRequest", Message: message}, true},
		{"as plain text", errors.New(groupManagerErrorText), true},
		// App-only Set-DistributionGroup -ManagedBy on a group the app does not
		// manage, verbatim from a tenant run.
		{"the RecipientTaskException that names the switch", &adminapi.APIError{Status: 400, Code: "BadRequest", Type: "Microsoft.Exchange.Management.Tasks.RecipientTaskException", Message: `The executing user is not in the current organization. You can specify "BypassSecurityGroupManagerCheck" to "Set-DistributionGroup" in Exchange Powershell.`}, true},
		{"another RecipientTaskException", &adminapi.APIError{Status: 400, Code: "BadRequest", Type: "Microsoft.Exchange.Management.Tasks.RecipientTaskException", Message: "The proxy address is already being used."}, false},
		// The exception type decides when there is one.
		{"another exception with a similar message", &adminapi.APIError{Status: 400, Type: "Microsoft.Exchange.Configuration.Tasks.TaskException", Message: message}, false},
		{"not found", &adminapi.APIError{Status: 404, Code: "NotFound", Type: "Microsoft.Exchange.Configuration.Tasks.ManagementObjectNotFoundException", Message: "The operation couldn't be performed because object 'x' couldn't be found."}, false},
		{"insufficient permissions for the cmdlet", &adminapi.APIError{Status: 403, Code: "Forbidden", Message: "You don't have sufficient permissions."}, false},
		{"no error", nil, false},
	}
	for _, c := range cases {
		if got := isGroupManagerRequired(c.err); got != c.want {
			t.Errorf("%s: isGroupManagerRequired = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestGetStringCoercesAdminAPIValues(t *testing.T) {
	obj := map[string]any{
		"Str":   "x",
		"Bool":  true,
		"Num":   float64(7),
		"List":  []any{"a", "b"},
		"Empty": []any{},
		"Nil":   nil,
	}
	cases := map[string]string{"Str": "x", "Bool": "true", "Num": "7", "List": "a,b", "Empty": "", "Nil": "", "Missing": ""}
	for k, want := range cases {
		if got := getString(obj, k); got != want {
			t.Errorf("getString(%q) = %q, want %q", k, got, want)
		}
	}
}

func TestGetIntCoercesAdminAPIValues(t *testing.T) {
	obj := map[string]any{
		"Num":  float64(25),
		"Str":  "7",
		"Bad":  "abc",
		"List": []any{1},
		"Nil":  nil,
	}
	cases := map[string]int64{"Num": 25, "Str": 7, "Bad": 0, "List": 0, "Nil": 0, "Missing": 0}
	for k, want := range cases {
		if got := getInt(obj, k); got != want {
			t.Errorf("getInt(%q) = %d, want %d", k, got, want)
		}
	}
}

func TestGetStringSliceDropsEmptyEntries(t *testing.T) {
	obj := map[string]any{
		"List":      []any{"a", "", "b"},
		"EmptyElem": []any{""},
		"Empty":     []any{},
		"Scalar":    "x",
		"EmptyStr":  "",
		"Nil":       nil,
	}
	cases := map[string][]string{"List": {"a", "b"}, "EmptyElem": {}, "Empty": {}, "Scalar": {"x"}, "EmptyStr": {}, "Nil": nil, "Missing": nil}
	for k, want := range cases {
		got := getStringSlice(obj, k)
		if (got == nil) != (want == nil) || len(got) != len(want) {
			t.Errorf("getStringSlice(%q) = %#v, want %#v", k, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("getStringSlice(%q) = %#v, want %#v", k, got, want)
			}
		}
	}
}

func TestObjectParamDecodesJSONOnly(t *testing.T) {
	cases := []struct {
		in   string
		want any
	}{
		{"Quarantine", "Quarantine"},
		{"Unlimited", "Unlimited"},
		{"true", "true"}, // scalars stay strings: only [..] / {..} are decoded
		{"7", "7"},
		{`["a","b"]`, []any{"a", "b"}},
		{` {"Key":"v"} `, map[string]any{"Key": "v"}},
		{`[not json`, `[not json`}, // malformed JSON is sent as-is
		{"", ""},
	}
	for _, c := range cases {
		if got := objectParam(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("objectParam(%q) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

func TestGetObjectJSONRoundTrips(t *testing.T) {
	obj := map[string]any{
		"Str":    "Quarantine",
		"Bool":   true,
		"Num":    float64(7),
		"List":   []any{"a", "b"},
		"Object": map[string]any{"Key": "v"},
		"Nil":    nil,
	}
	cases := map[string]string{
		"Str": "Quarantine", "Bool": "true", "Num": "7",
		"List": `["a","b"]`, "Object": `{"Key":"v"}`, "Nil": "", "Missing": "",
	}
	for k, want := range cases {
		if got := getObjectJSON(obj, k); got != want {
			t.Errorf("getObjectJSON(%q) = %q, want %q", k, got, want)
		}
	}
	// A jsonencode()-style config round-trips: write, read back, compare.
	for _, cfg := range []string{`["a","b"]`, `{"Key":"v"}`, "Quarantine"} {
		back := getObjectJSON(map[string]any{"X": objectParam(cfg)}, "X")
		if back != cfg {
			t.Errorf("round trip of %q read back as %q", cfg, back)
		}
	}
}

func TestListRemoveDelta(t *testing.T) {
	d := listRemoveDelta([]string{"a"})
	if d == nil || !reflect.DeepEqual(d.Remove, []string{"a"}) || d.Add != nil {
		t.Errorf("listRemoveDelta = %#v", d)
	}
}

func TestGetStateBoolPrefersStateOverBool(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want bool
	}{
		{"state enabled", map[string]any{"State": "Enabled"}, true},
		{"state disabled", map[string]any{"State": "Disabled"}, false},
		{"state case-insensitive", map[string]any{"State": "enabled"}, true},
		{"state wins over bool", map[string]any{"State": "Disabled", "Enabled": true}, false},
		{"bool fallback", map[string]any{"Enabled": true}, true},
		{"nil state falls back", map[string]any{"State": nil, "Enabled": true}, true},
		{"neither", map[string]any{}, false},
	}
	for _, c := range cases {
		if got := getStateBool(c.obj, "State", "Enabled"); got != c.want {
			t.Errorf("%s: getStateBool = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsNotFoundIgnoresMissingReferencedObject(t *testing.T) {
	referenced := &adminapi.APIError{
		Status:  404,
		Code:    "NotFound",
		Type:    "Microsoft.Exchange.Configuration.Tasks.ManagementObjectNotFoundException",
		Message: `Couldn't find object "user@contoso.onmicrosoft.com". Please make sure that it was spelled correctly or specify a different object.`,
	}
	replica := &adminapi.APIError{
		Status:  404,
		Code:    "NotFound",
		Type:    "Microsoft.Exchange.Configuration.Tasks.ManagementObjectNotFoundException",
		Message: "The operation couldn't be performed because object 'pr57cov-dg' couldn't be found on 'AS8P281A06DC005'.",
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"missing referenced object", referenced, false},
		{"wrapped missing referenced object", fmt.Errorf("Set-Mailbox: %w", referenced), false},
		{"replica lag on the addressed object", replica, true},
		{"wrapped replica lag", fmt.Errorf("Set-Mailbox: %w", replica), true},
		{"other 404", &adminapi.APIError{Status: 404, Code: "NotFound", Message: "The requested resource was not found."}, true},
		{"other error", errors.New("network timeout"), false},
	}
	for _, c := range cases {
		if got := isNotFound(c.err); got != c.want {
			t.Errorf("%s: isNotFound = %v, want %v", c.name, got, c.want)
		}
	}
}
