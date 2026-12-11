package provider

import (
	"context"
	"reflect"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/terraprovider/terraform-provider-exo/internal/clients"
)

var dkimObj = map[string]any{"Identity": "contoso.com", "Guid": "0a0e3a55-21c1-4a5b-9d0a-6f6d4f5b7c01", "Name": "contoso.com", "Domain": "contoso.com", "Enabled": true, "Selector1KeySize": 1024}

var dkimConfigured = map[string]attr.Value{
	"domain_name":         types.StringValue("contoso.com"),
	"enabled":             types.BoolValue(true),
	"publish_txt_records": types.BoolValue(true),
}

// A write-only attribute after a failed follow-up Set-*: no read shows it, so
// Create leaves a marker in the private state and the next Read nulls the
// attribute. This test hands Create and Read the private state as the framework
// server does (runCreate and runRead leave it nil).
func TestDkimWriteOnlyFailedFollowUp(t *testing.T) {
	ctx := context.Background()
	c, fake := newFakeClient(t, func(string, map[string]any) []map[string]any { return []map[string]any{dkimObj} })
	fake.FailCmdlet("Set-DkimSigningConfig", "refused")
	r := &dkimSigningConfigResource{client: c}

	var sr resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sr)
	objType := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	unknown, null := map[string]tftypes.Value{}, map[string]tftypes.Value{}
	for name, ty := range objType.AttributeTypes {
		unknown[name] = tftypes.NewValue(ty, tftypes.UnknownValue)
		null[name] = tftypes.NewValue(ty, nil)
	}
	plan := tfsdk.Plan{Schema: sr.Schema, Raw: tftypes.NewValue(objType, unknown)}
	config := tfsdk.Plan{Schema: sr.Schema, Raw: tftypes.NewValue(objType, null)}
	for name, value := range dkimConfigured {
		if d := plan.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
		if d := config.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
	}
	createResp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(objType, nil)}}
	private := reflect.ValueOf(&createResp).Elem().FieldByName("Private")
	private.Set(reflect.New(private.Type().Elem()))
	r.Create(ctx, resource.CreateRequest{Plan: plan, Config: tfsdk.Config{Schema: sr.Schema, Raw: config.Raw}}, &createResp)
	if createResp.Diagnostics.HasError() || createResp.Diagnostics.WarningsCount() != 1 {
		t.Fatalf("want one warning and no error")
	}
	var state dkimSigningConfigModel
	if d := createResp.State.Get(ctx, &state); d.HasError() {
		t.Fatal(d)
	}
	key, _ := createResp.Private.GetKey(ctx, "set_after_create_pending")
	if !state.PublishTxtRecords.ValueBool() || len(key) == 0 {
		t.Fatal("create must record the configured value and the key")
	}

	readReq := resource.ReadRequest{State: createResp.State}
	readResp := resource.ReadResponse{State: tfsdk.State{Schema: sr.Schema, Raw: createResp.State.Raw.Copy()}}
	readReq.Private, readResp.Private = createResp.Private, createResp.Private
	r.Read(ctx, readReq, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatal(readResp.Diagnostics)
	}
	var refreshed dkimSigningConfigModel
	if d := readResp.State.Get(ctx, &refreshed); d.HasError() {
		t.Fatal(d)
	}
	key, _ = readResp.Private.GetKey(ctx, "set_after_create_pending")
	if !refreshed.PublishTxtRecords.IsNull() || len(key) != 0 {
		t.Fatal("refresh must drop the write-only value and clear the key")
	}
}

// followUpTestProvider serves the generated DKIM resource through the framework's
// real protocol server, with the fake client as provider data.
type followUpTestProvider struct{ c *clients.Client }

func (p *followUpTestProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "exo"
}
func (p *followUpTestProvider) Schema(context.Context, provider.SchemaRequest, *provider.SchemaResponse) {
}
func (p *followUpTestProvider) Configure(_ context.Context, _ provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	resp.ResourceData = p.c
}
func (p *followUpTestProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{NewDkimSigningConfigResource}
}
func (p *followUpTestProvider) DataSources(context.Context) []func() datasource.DataSource {
	return nil
}

// The same sequence as Terraform core runs it, over the protocol: apply
// (create), refresh, plan, apply (update). State and private state travel as
// the bytes each response returned.
func TestDkimWriteOnlyRetriedOverProtocol(t *testing.T) {
	ctx := context.Background()
	c, fake := newFakeClient(t, func(string, map[string]any) []map[string]any { return []map[string]any{dkimObj} })
	fake.FailCmdlet("Set-DkimSigningConfig", "refused")
	srv := providerserver.NewProtocol6(&followUpTestProvider{c: c})()
	const typeName = "exo_dkim_signing_config"

	var sr resource.SchemaResponse
	(&dkimSigningConfigResource{}).Schema(ctx, resource.SchemaRequest{}, &sr)
	typ := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	dv := func(v tftypes.Value) *tfprotov6.DynamicValue {
		t.Helper()
		out, err := tfprotov6.NewDynamicValue(typ, v)
		if err != nil {
			t.Fatal(err)
		}
		return &out
	}
	attrs := func(d *tfprotov6.DynamicValue) map[string]tftypes.Value {
		t.Helper()
		v, err := d.Unmarshal(typ)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]tftypes.Value{}
		if err := v.As(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	check := func(step string, diags []*tfprotov6.Diagnostic, wantWarnings int) {
		t.Helper()
		warnings := 0
		for _, d := range diags {
			if d.Severity == tfprotov6.DiagnosticSeverityError {
				t.Fatalf("%s: error %s: %s", step, d.Summary, d.Detail)
			}
			warnings++
		}
		if warnings != wantWarnings {
			t.Fatalf("%s: want %d warning(s), got %d", step, wantWarnings, warnings)
		}
	}

	emptyObj := tftypes.Object{AttributeTypes: map[string]tftypes.Type{}}
	pc, err := tfprotov6.NewDynamicValue(emptyObj, tftypes.NewValue(emptyObj, map[string]tftypes.Value{}))
	if err != nil {
		t.Fatal(err)
	}
	cp, err := srv.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &pc})
	if err != nil {
		t.Fatal(err)
	}
	check("configure", cp.Diagnostics, 0)

	cfgVals := map[string]tftypes.Value{}
	for name, ty := range typ.AttributeTypes {
		cfgVals[name] = tftypes.NewValue(ty, nil)
	}
	cfgVals["domain_name"] = tftypes.NewValue(tftypes.String, "contoso.com")
	cfgVals["enabled"] = tftypes.NewValue(tftypes.Bool, true)
	cfgVals["publish_txt_records"] = tftypes.NewValue(tftypes.Bool, true)
	config := dv(tftypes.NewValue(typ, cfgVals))
	null := dv(tftypes.NewValue(typ, nil))

	// Create.
	plan1, err := srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: typeName, PriorState: null, ProposedNewState: config, Config: config})
	if err != nil {
		t.Fatal(err)
	}
	check("plan (create)", plan1.Diagnostics, 0)
	apply1, err := srv.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{TypeName: typeName, PriorState: null, PlannedState: plan1.PlannedState, Config: config, PlannedPrivate: plan1.PlannedPrivate})
	if err != nil {
		t.Fatal(err)
	}
	check("apply (create)", apply1.Diagnostics, 1)
	created := attrs(apply1.NewState)
	if !created["publish_txt_records"].Equal(tftypes.NewValue(tftypes.Bool, true)) || len(apply1.Private) == 0 {
		t.Fatal("create must return the configured value and a private state")
	}

	// The tenant accepts the Set from here on.
	fake.PassCmdlet("Set-DkimSigningConfig")

	// Refresh.
	read, err := srv.ReadResource(ctx, &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: apply1.NewState, Private: apply1.Private})
	if err != nil {
		t.Fatal(err)
	}
	check("refresh", read.Diagnostics, 0)
	refreshed := attrs(read.NewState)
	if !refreshed["publish_txt_records"].IsNull() {
		t.Fatal("refresh must drop the write-only value")
	}

	// Plan: what core proposes is the config, with the prior value where the
	// config leaves a computed attribute unset.
	proposed := map[string]tftypes.Value{}
	for name, v := range cfgVals {
		if v.IsNull() {
			v = refreshed[name]
		}
		proposed[name] = v
	}
	plan2, err := srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: typeName, PriorState: read.NewState, ProposedNewState: dv(tftypes.NewValue(typ, proposed)), Config: config, PriorPrivate: read.Private})
	if err != nil {
		t.Fatal(err)
	}
	check("plan (update)", plan2.Diagnostics, 0)
	planned := attrs(plan2.PlannedState)
	// Core replaces only for a RequiresReplace path whose planned value differs
	// from the prior one (an unconfigured computed attribute is unknown while
	// its RequiresReplace modifier runs, and UseStateForUnknown then restores it).
	var replace, changed []string
	for name, v := range planned {
		if !v.Equal(refreshed[name]) {
			changed = append(changed, name)
		}
	}
	for _, p := range plan2.RequiresReplace {
		name := string(p.Steps()[0].(tftypes.AttributeName))
		if !planned[name].Equal(refreshed[name]) {
			replace = append(replace, name)
		}
	}
	if !planned["publish_txt_records"].Equal(tftypes.NewValue(tftypes.Bool, true)) || len(changed) != 1 || len(replace) != 0 {
		t.Fatal("the plan must show the write-only value, and nothing else, as an in-place update")
	}

	// Apply the update.
	before := len(fake.Calls())
	apply2, err := srv.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{TypeName: typeName, PriorState: read.NewState, PlannedState: plan2.PlannedState, Config: config, PlannedPrivate: plan2.PlannedPrivate})
	if err != nil {
		t.Fatal(err)
	}
	check("apply (update)", apply2.Diagnostics, 0)
	var sent *fakeCall
	for _, call := range fake.Calls()[before:] {
		if call.Cmdlet == "Set-DkimSigningConfig" {
			sent = &call
		}
	}
	if sent == nil || sent.Params["PublishTxtRecords"] != true {
		t.Fatalf("the update must send PublishTxtRecords, calls: %s", cmdlets(fake.Calls()[before:]))
	}

	// A later refresh keeps the recorded value.
	read2, err := srv.ReadResource(ctx, &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: apply2.NewState, Private: apply2.Private})
	if err != nil {
		t.Fatal(err)
	}
	check("second refresh", read2.Diagnostics, 0)
	if v := attrs(read2.NewState)["publish_txt_records"]; !v.Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("second refresh: publish_txt_records=%s, want true", v)
	}
}
