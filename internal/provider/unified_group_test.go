package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// fakeUnifiedGroup answers New- and Get-UnifiedGroup for one group the way
// Exchange does: no Owner or Members property, ManagedBy as recipient names,
// and Name as "<display name>_<Entra object id>".
func fakeUnifiedGroup() func(string, map[string]any) []map[string]any {
	obj := map[string]any{
		"Identity": "example-m365_5b1f0f2e-8d0c-4f43-9a55-3c1d2e4f6a71", "Guid": "5b1f0f2e-8d0c-4f43-9a55-3c1d2e4f6a71",
		"Name": "example-m365_5b1f0f2e-8d0c-4f43-9a55-3c1d2e4f6a71", "DisplayName": "example-m365",
		"PrimarySmtpAddress": "example-m365@contoso.com", "AccessType": "Private",
		"ManagedBy": []any{"Owner"}, "HiddenGroupMembershipEnabled": true,
	}
	return func(cmdlet string, _ map[string]any) []map[string]any {
		switch cmdlet {
		case "New-UnifiedGroup", "Get-UnifiedGroup":
			out := map[string]any{}
			for k, v := range obj {
				out[k] = v
			}
			return []map[string]any{out}
		}
		return nil
	}
}

// #62: a refresh keeps the configured New-only values Get-UnifiedGroup does not
// return as configured, instead of reading values that forced replacement.
func TestUnifiedGroupReadKeepsCreateInputs(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeUnifiedGroup())
	r := &unifiedGroupResource{client: c}
	created := runCreate(t, r, map[string]attr.Value{
		"display_name":                    types.StringValue("example-m365"),
		"name":                            types.StringValue("example-m365"),
		"owner":                           types.StringValue("owner@contoso.com"),
		"members":                         stringSet("member@contoso.com"),
		"managed_by":                      stringSet("owner@contoso.com"),
		"hidden_group_membership_enabled": types.BoolValue(true),
	})
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	if got := fake.Calls()[0]; got.Cmdlet != "New-UnifiedGroup" || got.Params["Owner"] != "owner@contoso.com" {
		t.Fatalf("first call = %s %v, want New-UnifiedGroup with -Owner", got.Cmdlet, got.Params)
	}
	var prior unifiedGroupModel
	if d := created.State.Get(context.Background(), &prior); d.HasError() {
		t.Fatal(d)
	}
	// A value only a real read can produce: the fake returns true.
	prior.HiddenGroupMembershipEnabled = types.BoolValue(false)
	m := runRead(t, r, prior)
	if m.Owner.ValueString() != "owner@contoso.com" || m.Name.ValueString() != "example-m365" {
		t.Errorf("after refresh owner=%v name=%v, want the configured values", m.Owner, m.Name)
	}
	if !m.Members.Equal(stringSet("member@contoso.com")) || !m.ManagedBy.Equal(stringSet("owner@contoso.com")) {
		t.Errorf("after refresh members=%v managed_by=%v, want the configured values", m.Members, m.ManagedBy)
	}
	if !m.HiddenGroupMembershipEnabled.ValueBool() {
		t.Errorf("hidden_group_membership_enabled after refresh = %v, want true (read from Exchange)", m.HiddenGroupMembershipEnabled)
	}
}
