package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// runCreate runs r.Create for a configuration that sets exactly the attributes
// in set: they are known in the plan and the config, every other attribute is
// unknown in the plan and null in the config, as Terraform sends an
// unconfigured Optional+Computed attribute. r must already hold a (fake) client.
func runCreate(t *testing.T, r resource.Resource, set map[string]attr.Value) resource.CreateResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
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
	for name, value := range set {
		if d := plan.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
		if d := config.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
	}
	req := resource.CreateRequest{Plan: plan, Config: tfsdk.Config{Schema: sr.Schema, Raw: config.Raw}}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(objType, nil)}}
	r.Create(ctx, req, &resp)
	return resp
}

// runUpdate runs r.Update on an object in state prior with the plan Terraform
// computes when the configuration changes the attributes in set: their new
// values, and the state values everywhere else.
func runUpdate(t *testing.T, r resource.Resource, prior tfsdk.State, set map[string]attr.Value) resource.UpdateResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	plan := tfsdk.Plan{Schema: prior.Schema, Raw: prior.Raw.Copy()}
	for name, value := range set {
		if d := plan.SetAttribute(ctx, path.Root(name), value); d.HasError() {
			t.Fatal(d)
		}
	}
	req := resource.UpdateRequest{State: prior, Plan: plan, Config: tfsdk.Config{Schema: prior.Schema, Raw: plan.Raw.Copy()}}
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: prior.Schema, Raw: prior.Raw.Copy()}}
	r.Update(ctx, req, &resp)
	return resp
}

// runDelete runs r.Delete on an object in state prior.
func runDelete(t *testing.T, r resource.Resource, prior tfsdk.State) diag.Diagnostics {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp := resource.DeleteResponse{State: tfsdk.State{Schema: prior.Schema, Raw: prior.Raw.Copy()}}
	r.Delete(ctx, resource.DeleteRequest{State: prior}, &resp)
	return resp.Diagnostics
}

// cmdlets joins the names of the cmdlets called.
func cmdlets(calls []fakeCall) string {
	var names []string
	for _, c := range calls {
		names = append(names, c.Cmdlet)
	}
	return strings.Join(names, " ")
}

func stringSet(values ...string) types.Set {
	elems := make([]attr.Value, len(values))
	for i, v := range values {
		elems[i] = types.StringValue(v)
	}
	return types.SetValueMust(types.StringType, elems)
}

// runDataSource runs d.Read for a configuration that sets exactly the
// attributes in set (every other one null) and returns the resulting state.
// It fails the test on an error diagnostic.
func runDataSource(t *testing.T, d datasource.DataSource, set map[string]attr.Value) tfsdk.State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var sr datasource.SchemaResponse
	d.Schema(ctx, datasource.SchemaRequest{}, &sr)
	objType := sr.Schema.Type().TerraformType(ctx).(tftypes.Object)
	null := map[string]tftypes.Value{}
	for name, ty := range objType.AttributeTypes {
		null[name] = tftypes.NewValue(ty, nil)
	}
	cfg := tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(objType, null)}
	for name, value := range set {
		if diags := cfg.SetAttribute(ctx, path.Root(name), value); diags.HasError() {
			t.Fatal(diags)
		}
	}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(objType, nil)}}
	d.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: cfg.Raw}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	return resp.State
}
