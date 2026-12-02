package provider

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// runRead runs r.Read with prior as the state and returns the state left
// behind. r must already hold a (fake) client.
func runRead[M any](t *testing.T, r resource.Resource, prior M) M {
	t.Helper()
	ctx := context.Background()
	var sr resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sr)
	req := resource.ReadRequest{State: tfsdk.State{Schema: sr.Schema}}
	if d := req.State.Set(ctx, &prior); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.ReadResponse{State: tfsdk.State{Schema: sr.Schema, Raw: req.State.Raw.Copy()}}
	r.Read(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if resp.State.Raw.IsNull() {
		t.Fatal("state removed for an existing object")
	}
	var got M
	if d := resp.State.Get(ctx, &got); d.HasError() {
		t.Fatal(d)
	}
	return got
}

func getOnly(cmdlet string, obj map[string]any) func(string, map[string]any) []map[string]any {
	return func(c string, _ map[string]any) []map[string]any {
		if c != cmdlet {
			return nil
		}
		return []map[string]any{obj}
	}
}

const scopeID = "5f3c1a7e-0d6b-4c55-9b0e-3f1f2a9c7d11"

func managementScopeObj(filter string) map[string]any {
	return map[string]any{"Guid": scopeID, "Identity": "Sales scope", "Name": "Sales scope", "RecipientFilter": filter}
}

// #45: Get-ManagementScope returns -RecipientRestrictionFilter as RecipientFilter.
func TestManagementScopeReadsRecipientFilter(t *testing.T) {
	c, _ := newFakeClient(t, getOnly("Get-ManagementScope", managementScopeObj("Department -eq 'Sales'")))
	got := runRead(t, &managementScopeResource{client: c}, managementScopeModel{
		ID: types.StringValue(scopeID), Identity: types.StringValue(scopeID),
	})
	if got.RecipientRestrictionFilter.ValueString() != "Department -eq 'Sales'" {
		t.Errorf("recipient_restriction_filter = %s, want the RecipientFilter value", got.RecipientRestrictionFilter)
	}
}

// #45: the post-update wait must look for the new filter under RecipientFilter.
// With the right key it confirms after ReflectedReads reads; with a wrong key
// it would poll until the deadline.
func TestManagementScopeUpdateWaitsOnRecipientFilter(t *testing.T) {
	const want = "Department -eq 'Marketing'"
	c, fake := newFakeClient(t, func(cmdlet string, _ map[string]any) []map[string]any {
		if cmdlet == "Get-ManagementScope" {
			return []map[string]any{managementScopeObj(want)}
		}
		return nil
	})
	r := &managementScopeResource{client: c}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var sr resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sr)

	state := managementScopeModel{
		ID: types.StringValue(scopeID), Identity: types.StringValue(scopeID), Name: types.StringValue("Sales scope"),
		RecipientRestrictionFilter: types.StringValue("Department -eq 'Sales'"), Exclusive: types.BoolValue(false),
		RecipientRoot: types.StringValue(""),
	}
	plan := state
	plan.RecipientRestrictionFilter = types.StringValue(want)
	req := resource.UpdateRequest{
		State:  tfsdk.State{Schema: sr.Schema},
		Plan:   tfsdk.Plan{Schema: sr.Schema},
		Config: tfsdk.Config{Schema: sr.Schema},
	}
	if d := req.State.Set(ctx, &state); d.HasError() {
		t.Fatal(d)
	}
	if d := req.Plan.Set(ctx, &plan); d.HasError() {
		t.Fatal(d)
	}
	req.Config.Raw = req.Plan.Raw.Copy()
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: req.State.Raw.Copy()}}
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	gets := 0
	for _, call := range fake.Calls() {
		if call.Cmdlet == "Get-ManagementScope" {
			gets++
		}
	}
	if gets != 2 {
		t.Errorf("Get-ManagementScope called %d times after Set, want 2 (the wait did not see the new filter)", gets)
	}
}

// tf-msadmin#24/#27: a read-back that differs from state only in the case of
// an enum keeps the state's casing; a real change is taken.
func TestReadKeepsEnumCasing(t *testing.T) {
	for _, tc := range []struct{ prior, read, want string }{
		{"relaxed", "Relaxed", "relaxed"}, // case only: keep state
		{"simple", "Relaxed", "Relaxed"},  // real change: take the read-back
	} {
		obj := map[string]any{"Domain": "contoso.com", "Identity": "contoso.com", "Enabled": true, "HeaderCanonicalization": tc.read}
		c, _ := newFakeClient(t, getOnly("Get-DkimSigningConfig", obj))
		prior := importedDkim("contoso.com")
		prior.HeaderCanonicalization = types.StringValue(tc.prior)
		got := runRead(t, &dkimSigningConfigResource{client: c}, prior)
		if got.HeaderCanonicalization.ValueString() != tc.want {
			t.Errorf("prior %q, read %q: header_canonicalization = %s, want %q", tc.prior, tc.read, got.HeaderCanonicalization, tc.want)
		}
	}
}

// Values whose case carries meaning are not enum identifiers and stay exact:
// HH:mm (24 h) vs hh:mm (12 h) must show as drift.
func TestReadKeepsCaseSensitiveValuesExact(t *testing.T) {
	obj := map[string]any{"Identity": "user@contoso.com", "TimeFormat": "hh:mm", "DateFormat": "dd.MM.yyyy"}
	c, _ := newFakeClient(t, getOnly("Get-MailboxRegionalConfiguration", obj))
	got := runRead(t, &mailboxRegionalConfigurationResource{client: c}, mailboxRegionalConfigurationModel{
		ID: types.StringValue("user@contoso.com"), Identity: types.StringValue("user@contoso.com"),
		TimeFormat: types.StringValue("HH:mm"), DateFormat: types.StringValue("dd.mm.yyyy"),
	})
	if got.TimeFormat.ValueString() != "hh:mm" {
		t.Errorf("time_format = %s, want the read-back hh:mm", got.TimeFormat)
	}
	if got.DateFormat.ValueString() != "dd.MM.yyyy" {
		t.Errorf("date_format = %s, want the read-back dd.MM.yyyy", got.DateFormat)
	}
}
