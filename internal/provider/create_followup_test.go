package provider

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// fakeMailbox answers New-/Get-/Set-Mailbox for one shared mailbox and applies
// what Set-Mailbox sends, so a read after the write shows it. -Type converts
// the mailbox: it changes RecipientTypeDetails.
func fakeMailbox() func(string, map[string]any) []map[string]any {
	var mu sync.Mutex
	obj := map[string]any{
		"Identity": "example-shared", "Guid": "0a0e3a55-21c1-4a5b-9d0a-6f6d4f5b7c01", "Name": "example-shared",
		"DisplayName": "Example Shared", "RecipientTypeDetails": "SharedMailbox",
		"PrimarySmtpAddress": "example-shared@contoso.com", "AccountDisabled": true,
		"HiddenFromAddressListsEnabled": false,
		"EmailAddresses":                []any{"SMTP:example-shared@contoso.com"},
		"GrantSendOnBehalfTo":           []any{},
	}
	return func(cmdlet string, params map[string]any) []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		switch cmdlet {
		case "Set-Mailbox":
			for _, key := range []string{"HiddenFromAddressListsEnabled", "EmailAddresses", "GrantSendOnBehalfTo"} {
				if v, ok := params[key]; ok {
					obj[key] = v
				}
			}
			if t, ok := params["Type"].(string); ok {
				for details, name := range map[string]string{"EquipmentMailbox": "Equipment", "RoomMailbox": "Room", "SharedMailbox": "Shared", "UserMailbox": "Regular"} {
					if name == t {
						obj["RecipientTypeDetails"] = details
					}
				}
			}
			return nil
		case "New-Mailbox", "Get-Mailbox":
			out := map[string]any{}
			for k, v := range obj {
				out[k] = v
			}
			return []map[string]any{out}
		}
		return nil
	}
}

var sharedMailboxWithSetOnlyAttributes = map[string]attr.Value{
	"name":                              types.StringValue("example-shared"),
	"display_name":                      types.StringValue("Example Shared"),
	"primary_smtp_address":              types.StringValue("example-shared@contoso.com"),
	"shared":                            types.BoolValue(true),
	"hidden_from_address_lists_enabled": types.BoolValue(true),
	"email_addresses":                   stringSet("SMTP:example-shared@contoso.com", "smtp:example-alias@contoso.com"),
	"grant_send_on_behalf_to":           stringSet("Some Recipient"),
}

// Attributes that only Set-Mailbox accepts are written in the same Create.
func TestMailboxCreateAppliesSetOnlyAttributes(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, sharedMailboxWithSetOnlyAttributes)
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	var set *fakeCall
	for _, call := range fake.Calls() {
		if call.Cmdlet == "Set-Mailbox" {
			if set != nil {
				t.Fatalf("more than one Set-Mailbox: %s", cmdlets(fake.Calls()))
			}
			set = &call
		}
	}
	if set == nil {
		t.Fatalf("no Set-Mailbox after New-Mailbox: %s", cmdlets(fake.Calls()))
	}
	if set.Params["Identity"] != "example-shared" || set.Params["HiddenFromAddressListsEnabled"] != true {
		t.Errorf("Set-Mailbox params: %v", set.Params)
	}
	if got, ok := set.Params["EmailAddresses"].([]any); !ok || len(got) != 2 {
		t.Errorf("EmailAddresses: %v", set.Params["EmailAddresses"])
	}
	if got, ok := set.Params["GrantSendOnBehalfTo"].([]any); !ok || len(got) != 1 || got[0] != "Some Recipient" {
		t.Errorf("GrantSendOnBehalfTo: %v", set.Params["GrantSendOnBehalfTo"])
	}
	// Set-Mailbox carries only the configured attributes New-Mailbox does not
	// take. Name, DisplayName, PrimarySmtpAddress and Shared went to
	// New-Mailbox, and AccountDisabled is not configured here. (A configured
	// Set-only value is sent even when it matches what New-Mailbox left, see
	// TestMailboxCreateSendsConfiguredValuesBeforeTheRead.)
	for _, key := range []string{"Name", "DisplayName", "PrimarySmtpAddress", "Shared", "AccountDisabled"} {
		if _, sent := set.Params[key]; sent {
			t.Errorf("Set-Mailbox must not send %s: %v", key, set.Params)
		}
	}
	var state mailboxModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	if !state.HiddenFromAddressListsEnabled.ValueBool() || len(state.EmailAddresses.Elements()) != 2 || len(state.GrantSendOnBehalfTo.Elements()) != 1 {
		t.Errorf("state: hidden=%v addresses=%v delegates=%v", state.HiddenFromAddressListsEnabled, state.EmailAddresses, state.GrantSendOnBehalfTo)
	}
}

// Without a configured Set-only attribute there is no second call.
func TestMailboxCreateSkipsSetWithoutSetOnlyAttributes(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, map[string]attr.Value{
		"name":         types.StringValue("example-shared"),
		"display_name": types.StringValue("Example Shared"),
		"shared":       types.BoolValue(true),
	})
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	if got := cmdlets(fake.Calls()); got != "New-Mailbox Get-Mailbox" {
		t.Errorf("want New-Mailbox and one read, got %s", got)
	}
}

// A configured Set-only attribute is sent before the object is read, also
// when New-Mailbox already left the configured value: nothing is read yet to
// compare with.
func TestMailboxCreateSendsConfiguredValuesBeforeTheRead(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, map[string]attr.Value{
		"name":                              types.StringValue("example-shared"),
		"display_name":                      types.StringValue("Example Shared"),
		"shared":                            types.BoolValue(true),
		"account_disabled":                  types.BoolValue(true),  // what a new shared mailbox has
		"hidden_from_address_lists_enabled": types.BoolValue(false), // the default
	})
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	calls := fake.Calls()
	if got := cmdlets(calls); !strings.HasPrefix(got, "New-Mailbox Set-Mailbox Get-Mailbox") || strings.Count(got, "Set-Mailbox") != 1 {
		t.Fatalf("want New, one Set, then the read, got %s", got)
	}
	if set := calls[1].Params; set["AccountDisabled"] != true || set["HiddenFromAddressListsEnabled"] != false {
		t.Errorf("Set-Mailbox params: %v", set)
	}
}

// A failed follow-up Set-Mailbox must not fail the create. Terraform taints a
// resource whose create returned an error and replaces it on the next apply,
// which would delete the mailbox that was just created. The create therefore
// succeeds with a warning and saves the state; the next refresh reads the real
// values, and the next plan shows the missing settings as an in-place update.
func TestMailboxCreateSurvivesFailedFollowUp(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	fake.FailCmdlet("Set-Mailbox", "the follow-up was refused")
	r := &mailboxResource{client: c}
	resp := runCreate(t, r, sharedMailboxWithSetOnlyAttributes)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create must not return an error after New-Mailbox succeeded: %v", resp.Diagnostics)
	}
	if resp.Diagnostics.WarningsCount() != 1 || !strings.Contains(resp.Diagnostics.Warnings()[0].Detail(), "the follow-up was refused") {
		t.Fatalf("want one warning carrying the error, got %v", resp.Diagnostics)
	}
	if resp.State.Raw.IsNull() {
		t.Fatal("the created mailbox must be in the state")
	}
	if got := cmdlets(fake.Calls()); strings.Contains(got, "Remove-Mailbox") || strings.Count(got, "Set-Mailbox") != 1 {
		t.Errorf("calls: %s", got)
	}
	// The next refresh shows what the tenant really has, so the next plan retries.
	var state mailboxModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	refreshed := runRead(t, r, state)
	if refreshed.HiddenFromAddressListsEnabled.ValueBool() || len(refreshed.EmailAddresses.Elements()) != 1 {
		t.Errorf("refresh must read the real values: hidden=%v addresses=%v", refreshed.HiddenFromAddressListsEnabled, refreshed.EmailAddresses)
	}
}

// The follow-up Set-Mailbox went through, and the read-back after it fails. The
// mailbox exists and has been changed, so the create must not return an error:
// Terraform would taint it and replace it on the next apply, or, without a
// state, lose track of it. The create succeeds with a warning and saves what
// New-Mailbox returned together with the configured values.
func TestMailboxCreateSurvivesFailedReadBack(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	fake.FailCmdlet("Get-Mailbox", "the read was refused")
	r := &mailboxResource{client: c}
	resp := runCreate(t, r, sharedMailboxWithSetOnlyAttributes)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create must not return an error after New-Mailbox and Set-Mailbox succeeded: %v", resp.Diagnostics)
	}
	w := resp.Diagnostics.Warnings()
	if len(w) != 1 || w[0].Summary() != "Get-Mailbox after Set-Mailbox failed" || !strings.Contains(w[0].Detail(), "the read was refused") {
		t.Fatalf("want one warning carrying the error of the read, got %v", resp.Diagnostics)
	}
	if got := cmdlets(fake.Calls()); got != "New-Mailbox Set-Mailbox Get-Mailbox" {
		t.Errorf("want New, the follow-up and the one read that failed, and no Remove-Mailbox, got %s", got)
	}
	if resp.State.Raw.IsNull() {
		t.Fatal("the created mailbox must be in the state")
	}
	var state mailboxModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	// The id and identity come from what New-Mailbox returned, the settings from
	// the configuration.
	if state.ID.ValueString() != "0a0e3a55-21c1-4a5b-9d0a-6f6d4f5b7c01" || state.Identity.ValueString() != "example-shared" {
		t.Errorf("state: id=%v identity=%v, want those of the create response", state.ID, state.Identity)
	}
	if !state.HiddenFromAddressListsEnabled.ValueBool() || len(state.EmailAddresses.Elements()) != 2 || len(state.GrantSendOnBehalfTo.Elements()) != 1 {
		t.Errorf("state: hidden=%v addresses=%v delegates=%v, want the configured values", state.HiddenFromAddressListsEnabled, state.EmailAddresses, state.GrantSendOnBehalfTo)
	}
	if !resp.State.Raw.IsFullyKnown() {
		t.Error("the saved state holds an unknown value")
	}
	// Once reads work again, the next refresh finds the mailbox by that
	// identity, with what the follow-up applied.
	fake.PassCmdlet("Get-Mailbox")
	if refreshed := runRead(t, r, state); !refreshed.HiddenFromAddressListsEnabled.ValueBool() || len(refreshed.EmailAddresses.Elements()) != 2 {
		t.Errorf("refresh: hidden=%v addresses=%v", refreshed.HiddenFromAddressListsEnabled, refreshed.EmailAddresses)
	}
}

// Without a follow-up nothing has been changed after New-Mailbox, and a
// read-back that fails still fails the create, as it did before.
func TestMailboxCreateWithoutFollowUpFailsOnFailedReadBack(t *testing.T) {
	c, fake := newFakeClient(t, fakeMailbox())
	fake.FailCmdlet("Get-Mailbox", "the read was refused")
	resp := runCreate(t, &mailboxResource{client: c}, map[string]attr.Value{
		"name":         types.StringValue("example-shared"),
		"display_name": types.StringValue("Example Shared"),
		"shared":       types.BoolValue(true),
	})
	if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Errorf("want an error and no state, got %v", resp.Diagnostics)
	}
	if got := cmdlets(fake.Calls()); strings.Contains(got, "Set-Mailbox") {
		t.Errorf("no follow-up expected, got %s", got)
	}
}

// exampleGroupHidden is exampleGroup with an attribute that only
// Set-DistributionGroup takes.
func exampleGroupHidden() map[string]attr.Value {
	set := map[string]attr.Value{"hidden_from_address_lists_enabled": types.BoolValue(true)}
	for k, v := range exampleGroup {
		set[k] = v
	}
	return set
}

// #54 and #55 together, the app-only path: the follow-up Set-DistributionGroup
// of a group the caller does not manage (an app never does) first goes out
// without the switch, gets the manager error and is repeated once with the
// switch. That call applies the settings, so the create has no warning.
func TestDistributionGroupFollowUpSendsSwitchAfterManagerError(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	fake.RequireGroupManager("Set-DistributionGroup", "Update-DistributionGroupMember", "Remove-DistributionGroup")
	r := &distributionGroupResource{client: c}
	resp := runCreate(t, r, exampleGroupHidden())
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	calls := fake.Calls()
	if got := groupWrites(calls); got != "New-DistributionGroup Set-DistributionGroup Set-DistributionGroup+Bypass" {
		t.Fatalf("writes: %s", got)
	}
	// Both attempts precede the read-back, and the repeated one carries the
	// setting.
	if got := cmdlets(calls[:3]); got != "New-DistributionGroup Set-DistributionGroup Set-DistributionGroup" {
		t.Errorf("want New and both Set calls before the first read, got %s", cmdlets(calls))
	}
	if set := calls[2].Params; set["Identity"] != "example-group" || set["HiddenFromAddressListsEnabled"] != true {
		t.Errorf("the repeated Set-DistributionGroup: %v", set)
	}
	var state distributionGroupModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	if !state.HiddenFromAddressListsEnabled.ValueBool() || len(state.Members.Elements()) != 1 {
		t.Errorf("state: hidden=%v members=%v", state.HiddenFromAddressListsEnabled, state.Members)
	}
	// The state keeps a configured value whatever the service did with it, so
	// only a read shows that the repeated call applied the setting: the fake
	// stores what a Set-DistributionGroup it accepts sends, and nothing of the
	// call it refused.
	if refreshed := runRead(t, r, state); !refreshed.HiddenFromAddressListsEnabled.ValueBool() {
		t.Error("the group is not hidden after the repeated Set-DistributionGroup")
	}
}

// A caller Exchange accepts sends the follow-up once, without the switch.
func TestDistributionGroupFollowUpSendsNoSwitchWithoutTheError(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	r := &distributionGroupResource{client: c}
	resp := runCreate(t, r, exampleGroupHidden())
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	if got := groupWrites(fake.Calls()); got != "New-DistributionGroup Set-DistributionGroup" {
		t.Errorf("writes: %s", got)
	}
	var state distributionGroupModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	if refreshed := runRead(t, r, state); !refreshed.HiddenFromAddressListsEnabled.ValueBool() {
		t.Error("the group is not hidden after Set-DistributionGroup")
	}
}

// The switch is refused as well, as for a caller without the role it needs:
// the result of the repeated call is the warning, and the group is in the
// state.
func TestDistributionGroupFollowUpWarnsWhenTheSwitchIsRefused(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	fake.DenyWhen(func(cmdlet string, params map[string]any) *fakeError {
		switch {
		case cmdlet != "Set-DistributionGroup":
			return nil
		case params["BypassSecurityGroupManagerCheck"] == true:
			return &fakeError{Message: "A parameter cannot be found that matches parameter name 'BypassSecurityGroupManagerCheck'."}
		}
		return groupManagerError
	})
	r := &distributionGroupResource{client: c}
	resp := runCreate(t, r, exampleGroupHidden())
	if resp.Diagnostics.HasError() {
		t.Fatalf("create must not fail after New-DistributionGroup succeeded: %v", resp.Diagnostics)
	}
	w := resp.Diagnostics.Warnings()
	if len(w) != 1 || !strings.Contains(w[0].Detail(), "A parameter cannot be found") {
		t.Fatalf("want one warning with the error of the repeated call, got %v", resp.Diagnostics)
	}
	if got := groupWrites(fake.Calls()); got != "New-DistributionGroup Set-DistributionGroup Set-DistributionGroup+Bypass" {
		t.Errorf("writes: %s", got)
	}
	if resp.State.Raw.IsNull() {
		t.Fatal("the created group must be in the state")
	}
	// Neither call went through, so the group is not hidden: the state records
	// the configured value, and the next read shows the real one as drift.
	var state distributionGroupModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	if refreshed := runRead(t, r, state); !state.HiddenFromAddressListsEnabled.ValueBool() || refreshed.HiddenFromAddressListsEnabled.ValueBool() {
		t.Errorf("want the configured value in the state and the real one after a read: state=%v read=%v", state.HiddenFromAddressListsEnabled, refreshed.HiddenFromAddressListsEnabled)
	}
}
