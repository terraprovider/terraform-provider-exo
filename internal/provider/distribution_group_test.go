package provider

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/terraprovider/go-exoscc/exo"
)

// fakeDistributionGroup answers the DistributionGroup cmdlets and their member
// cmdlets for one group, and applies what New, Set and the member replacement
// send, so a read after a write shows it.
func fakeDistributionGroup() func(string, map[string]any) []map[string]any {
	var mu sync.Mutex
	obj := map[string]any{
		"Identity": "example-group", "Guid": "0a0e3a55-21c1-4a5b-9d0a-6f6d4f5b7c02", "Name": "example-group",
		"DisplayName": "Example Group", "PrimarySmtpAddress": "example-group@contoso.com",
		"HiddenFromAddressListsEnabled": false,
	}
	var members []any
	return func(cmdlet string, params map[string]any) []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		switch cmdlet {
		case "New-DistributionGroup":
			members, _ = params["Members"].([]any)
			// Like Exchange: no Type property, the kind of group is in
			// RecipientTypeDetails (a group without -Type is a distribution group).
			// With the hosting forest prefix, never as configured; no Notes at all.
			obj["OrganizationalUnit"] = "eurprd01.prod.outlook.com/Microsoft Exchange Hosted Organizations/contoso.onmicrosoft.com"
			obj["RecipientTypeDetails"] = "MailUniversalDistributionGroup"
			if params["Type"] == "Security" {
				obj["RecipientTypeDetails"] = "MailUniversalSecurityGroup"
			}
			if params["RoomList"] == true {
				obj["RecipientTypeDetails"] = "RoomList"
			}
			setManagedBy(obj, params)
		case "Set-DistributionGroup":
			for _, key := range []string{"DisplayName", "HiddenFromAddressListsEnabled"} {
				if v, ok := params[key]; ok {
					obj[key] = v
				}
			}
			setManagedBy(obj, params)
			return nil
		case "Update-DistributionGroupMember":
			members, _ = params["Members"].([]any)
			return nil
		case "Get-DistributionGroupMember":
			out := []map[string]any{}
			for _, m := range members {
				out = append(out, map[string]any{"Name": m})
			}
			return out
		case "Get-DistributionGroup":
		default:
			return nil
		}
		out := map[string]any{}
		for k, v := range obj {
			out[k] = v
		}
		return []map[string]any{out}
	}
}

// setManagedBy stores -ManagedBy like Exchange returns it: as recipient names,
// for cloud users their Entra object id, never as configured (e.g. UPNs).
func setManagedBy(obj, params map[string]any) {
	owners, ok := params["ManagedBy"].([]any)
	if !ok {
		return
	}
	names := make([]any, len(owners))
	for i := range owners {
		names[i] = "5206317b-6751-4772-b97d-c40f32c65a1" + string(rune('0'+i))
	}
	obj["ManagedBy"] = names
}

var exampleGroup = map[string]attr.Value{
	"name":         types.StringValue("example-group"),
	"display_name": types.StringValue("Example Group"),
	"members":      stringSet("member-one"),
}

// groupWrites returns the cmdlets that change the group, each with "+Bypass"
// when it carried -BypassSecurityGroupManagerCheck.
func groupWrites(calls []fakeCall) string {
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c.Cmdlet, "Get-") {
			continue
		}
		name := c.Cmdlet
		if c.Params["BypassSecurityGroupManagerCheck"] == true {
			name += "+Bypass"
		}
		out = append(out, name)
	}
	return strings.Join(out, " ")
}

// createExampleGroup creates the group through the fake and returns its state.
func createExampleGroup(t *testing.T, r *distributionGroupResource) tfsdk.State {
	t.Helper()
	resp := runCreate(t, r, exampleGroup)
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	return resp.State
}

// #54: the members go in with New-DistributionGroup. A separate
// Update-DistributionGroupMember after the create is what failed app-only and
// left the group outside the state.
func TestDistributionGroupCreateSendsMembersWithNew(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	// Also a caller who would need the switch for every later write.
	fake.RequireGroupManager("Set-DistributionGroup", "Update-DistributionGroupMember", "Remove-DistributionGroup")
	state := createExampleGroup(t, &distributionGroupResource{client: c})
	calls := fake.Calls()
	if got := groupWrites(calls); got != "New-DistributionGroup" {
		t.Fatalf("want New-DistributionGroup as the only write, got %s", got)
	}
	if got, ok := calls[0].Params["Members"].([]any); !ok || len(got) != 1 || got[0] != "member-one" {
		t.Errorf("New-DistributionGroup -Members = %v, want [member-one]", calls[0].Params["Members"])
	}
	var m distributionGroupModel
	if d := state.Get(context.Background(), &m); d.HasError() {
		t.Fatal(d)
	}
	if len(m.Members.Elements()) != 1 {
		t.Errorf("members in state = %v", m.Members)
	}
}

var changedGroup = map[string]attr.Value{
	"display_name": types.StringValue("Renamed Group"),
	"members":      stringSet("member-one", "member-two"),
}

// A caller who is no manager of the group (an app never is): the Set, the
// member replacement and the Remove first go out without the switch, Exchange
// answers each with the manager error, and each is repeated once with the
// switch.
func TestDistributionGroupSendsSwitchAfterManagerError(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	fake.RequireGroupManager("Set-DistributionGroup", "Update-DistributionGroupMember", "Remove-DistributionGroup")
	r := &distributionGroupResource{client: c}
	state := createExampleGroup(t, r)
	mark := len(fake.Calls())

	updated := runUpdate(t, r, state, changedGroup)
	if updated.Diagnostics.HasError() {
		t.Fatal(updated.Diagnostics)
	}
	if got := groupWrites(fake.Calls()[mark:]); got != "Set-DistributionGroup Set-DistributionGroup+Bypass Update-DistributionGroupMember Update-DistributionGroupMember+Bypass" {
		t.Errorf("update: %s", got)
	}
	var m distributionGroupModel
	if d := updated.State.Get(context.Background(), &m); d.HasError() {
		t.Fatal(d)
	}
	if m.DisplayName.ValueString() != "Renamed Group" || len(m.Members.Elements()) != 2 {
		t.Errorf("state after update: display_name=%v members=%v", m.DisplayName, m.Members)
	}
	// The repeated calls carry what the first ones did.
	for _, call := range fake.Calls()[mark:] {
		switch {
		case call.Params["BypassSecurityGroupManagerCheck"] != true:
		case call.Cmdlet == "Set-DistributionGroup" && call.Params["DisplayName"] != "Renamed Group":
			t.Errorf("the repeated Set-DistributionGroup lost the change: %v", call.Params)
		case call.Cmdlet == "Update-DistributionGroupMember" && len(call.Params["Members"].([]any)) != 2:
			t.Errorf("the repeated Update-DistributionGroupMember lost the members: %v", call.Params)
		}
	}

	mark = len(fake.Calls())
	if d := runDelete(t, r, updated.State); d.HasError() {
		t.Fatal(d)
	}
	if got := groupWrites(fake.Calls()[mark:]); got != "Remove-DistributionGroup Remove-DistributionGroup+Bypass" {
		t.Errorf("delete: %s", got)
	}
}

// A caller Exchange accepts, e.g. a manager of the group who holds only
// Recipient Management, never sends the switch: it needs a role of its own, so
// sending it would make these calls fail.
func TestDistributionGroupSendsNoSwitchWithoutTheError(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	r := &distributionGroupResource{client: c}
	state := createExampleGroup(t, r)
	updated := runUpdate(t, r, state, changedGroup)
	if updated.Diagnostics.HasError() {
		t.Fatal(updated.Diagnostics)
	}
	if d := runDelete(t, r, updated.State); d.HasError() {
		t.Fatal(d)
	}
	if got := groupWrites(fake.Calls()); got != "New-DistributionGroup Set-DistributionGroup Update-DistributionGroupMember Remove-DistributionGroup" {
		t.Errorf("writes: %s", got)
	}
}

// Another error is not answered with the switch: the call is made once and
// fails the operation.
func TestDistributionGroupOtherErrorIsNotRetried(t *testing.T) {
	t.Parallel()
	for _, cmdlet := range []string{"Set-DistributionGroup", "Update-DistributionGroupMember", "Remove-DistributionGroup"} {
		c, fake := newFakeClient(t, fakeDistributionGroup())
		r := &distributionGroupResource{client: c}
		state := createExampleGroup(t, r)
		fake.FailCmdlet(cmdlet, "refused for another reason")
		mark := len(fake.Calls())
		var d diag.Diagnostics
		if cmdlet == "Remove-DistributionGroup" {
			d = runDelete(t, r, state)
		} else {
			d = runUpdate(t, r, state, changedGroup).Diagnostics
		}
		if d.ErrorsCount() != 1 || !strings.Contains(d.Errors()[0].Detail(), "refused for another reason") {
			t.Errorf("%s: want the error of the call, got %v", cmdlet, d)
		}
		if got := strings.Count(groupWrites(fake.Calls()[mark:]), cmdlet); got != 1 {
			t.Errorf("%s: called %d times, want once: %s", cmdlet, got, groupWrites(fake.Calls()[mark:]))
		}
		if strings.Contains(groupWrites(fake.Calls()), "+Bypass") {
			t.Errorf("%s: the switch was sent after an error that is not the manager error", cmdlet)
		}
	}
}

// The manager error as the Admin API client returns it, from the wire to the
// helper that decides about the switch.
func TestGroupManagerErrorThroughTheClient(t *testing.T) {
	c, fake := newFakeClient(t, fakeDistributionGroup())
	fake.RequireGroupManager("Set-DistributionGroup")
	_, err := c.EXO.SetDistributionGroup(context.Background(), exo.SetDistributionGroupParams{Identity: "example-group"})
	if err == nil || err.Error() != groupManagerErrorText {
		t.Fatalf("error = %v, want %q", err, groupManagerErrorText)
	}
	if !isGroupManagerRequired(err) {
		t.Error("isGroupManagerRequired does not recognise the manager error of the client")
	}
}

// #58: type is read from RecipientTypeDetails and copy_owner_to_member keeps
// its configured value, so a refresh no longer plans a replacement.
func TestDistributionGroupReadKeepsTypeAndCopyOwner(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"Security", "Distribution"} {
		c, _ := newFakeClient(t, fakeDistributionGroup())
		r := &distributionGroupResource{client: c}
		created := runCreate(t, r, map[string]attr.Value{
			"name":                 types.StringValue("example-group"),
			"type":                 types.StringValue(typ),
			"copy_owner_to_member": types.BoolValue(true),
			"notes":                types.StringValue("a note"),
			"organizational_unit":  types.StringValue("contoso.onmicrosoft.com"),
		})
		if created.Diagnostics.HasError() {
			t.Fatal(created.Diagnostics)
		}
		var prior distributionGroupModel
		if d := created.State.Get(context.Background(), &prior); d.HasError() {
			t.Fatal(d)
		}
		// type is read, not kept: seed the other value, the fake returns typ.
		prior.Type = types.StringValue(map[string]string{"Security": "Distribution", "Distribution": "Security"}[typ])
		m := runRead(t, r, prior)
		if m.Type.ValueString() != typ {
			t.Errorf("%s: type after refresh = %v, want %q", typ, m.Type, typ)
		}
		if !m.CopyOwnerToMember.ValueBool() {
			t.Errorf("%s: copy_owner_to_member after refresh = %v, want true", typ, m.CopyOwnerToMember)
		}
		if m.Notes.ValueString() != "a note" || m.OrganizationalUnit.ValueString() != "contoso.onmicrosoft.com" {
			t.Errorf("%s: notes=%v organizational_unit=%v after refresh, want the configured values", typ, m.Notes, m.OrganizationalUnit)
		}
	}
}

// managed_by reads back as recipient names, not as configured: a refresh
// stored the names and every plan showed an update back to the UPNs. The
// resource keeps the configured value; the data sources return the API one.
func TestDistributionGroupKeepsManagedBy(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeDistributionGroup())
	r := &distributionGroupResource{client: c}
	set := map[string]attr.Value{
		"name":       types.StringValue("example-group"),
		"managed_by": stringSet("owner@contoso.com"),
	}
	created := runCreate(t, r, set)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	var prior distributionGroupModel
	if d := created.State.Get(context.Background(), &prior); d.HasError() {
		t.Fatal(d)
	}
	if m := runRead(t, r, prior); !m.ManagedBy.Equal(stringSet("owner@contoso.com")) {
		t.Errorf("after refresh managed_by = %v, want the configured value", m.ManagedBy)
	}

	set["managed_by"] = stringSet("other@contoso.com")
	updated := runUpdate(t, r, created.State, set)
	if updated.Diagnostics.HasError() {
		t.Fatal(updated.Diagnostics)
	}
	var after distributionGroupModel
	if d := updated.State.Get(context.Background(), &after); d.HasError() {
		t.Fatal(d)
	}
	if !after.ManagedBy.Equal(stringSet("other@contoso.com")) {
		t.Errorf("after update managed_by = %v, want the configured value", after.ManagedBy)
	}
	var sent bool
	for _, call := range fake.Calls() {
		if call.Cmdlet == "Set-DistributionGroup" && call.Params["ManagedBy"] != nil {
			sent = true
		}
	}
	if !sent {
		t.Error("update did not send -ManagedBy")
	}

	var one distributionGroupModel
	state := runDataSource(t, &distributionGroupDataSource{client: c}, map[string]attr.Value{"identity": types.StringValue("example-group")})
	if d := state.Get(context.Background(), &one); d.HasError() {
		t.Fatal(d)
	}
	if !one.ManagedBy.Equal(stringSet("5206317b-6751-4772-b97d-c40f32c65a10")) {
		t.Errorf("data source managed_by = %v, want the API value", one.ManagedBy)
	}
}

// room_list is read from RecipientTypeDetails = RoomList: Get-DistributionGroup
// has no RoomList property, so it read back false on every plan.
func TestDistributionGroupReadsRoomList(t *testing.T) {
	t.Parallel()
	c, _ := newFakeClient(t, fakeDistributionGroup())
	r := &distributionGroupResource{client: c}
	created := runCreate(t, r, map[string]attr.Value{
		"name":      types.StringValue("example-rooms"),
		"type":      types.StringValue("Distribution"),
		"room_list": types.BoolValue(true),
	})
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	var prior distributionGroupModel
	if d := created.State.Get(context.Background(), &prior); d.HasError() {
		t.Fatal(d)
	}
	prior.RoomList = types.BoolValue(false) // only a real read gives true
	m := runRead(t, r, prior)
	if !m.RoomList.ValueBool() || m.Type.ValueString() != "Distribution" {
		t.Errorf("after refresh room_list=%v type=%v, want true and Distribution", m.RoomList, m.Type)
	}
}

// organizational_unit is write-only for the resource, but the data sources
// still return the API value (DataSourceReads), and the plural one sets the
// never-read write-only attributes to typed nulls.
func TestDistributionGroupDataSourcesReadOrganizationalUnit(t *testing.T) {
	t.Parallel()
	const ou = "eurprd01.prod.outlook.com/Microsoft Exchange Hosted Organizations/contoso.onmicrosoft.com"
	respond := func(cmdlet string, _ map[string]any) []map[string]any {
		if cmdlet != "Get-DistributionGroup" {
			return nil
		}
		return []map[string]any{{
			"Identity": "example-group", "Guid": "0a0e3a55-21c1-4a5b-9d0a-6f6d4f5b7c02", "Name": "example-group",
			"RecipientTypeDetails": "MailUniversalSecurityGroup", "OrganizationalUnit": ou,
		}}
	}
	c, _ := newFakeClient(t, respond)
	ctx := context.Background()

	var one distributionGroupModel
	state := runDataSource(t, &distributionGroupDataSource{client: c}, map[string]attr.Value{"identity": types.StringValue("example-group")})
	if d := state.Get(ctx, &one); d.HasError() {
		t.Fatal(d)
	}
	if one.OrganizationalUnit.ValueString() != ou || one.Type.ValueString() != "Security" {
		t.Errorf("data source: organizational_unit=%v type=%v, want the API value and Security", one.OrganizationalUnit, one.Type)
	}

	var list distributionGroupListModel
	state = runDataSource(t, &distributionGroupListDataSource{client: c}, nil)
	if d := state.Get(ctx, &list); d.HasError() {
		t.Fatal(d)
	}
	if len(list.Items) != 1 || list.Items[0].OrganizationalUnit.ValueString() != ou {
		t.Fatalf("list data source: %+v, want one group with the API organizational_unit", list.Items)
	}
	if e := list.Items[0]; !e.Notes.IsNull() || !e.CopyOwnerToMember.IsNull() {
		t.Errorf("list data source: notes=%v copy_owner_to_member=%v, want null (never read)", e.Notes, e.CopyOwnerToMember)
	}
}
