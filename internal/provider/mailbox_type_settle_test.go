package provider

import (
	"context"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// staleTypeRead wraps a mailbox fake: the nth Get-Mailbox after a
// Set-Mailbox -Type (counted from 1) answers with the type the mailbox had
// before, like a domain controller the conversion has not reached yet (#51).
// nth 0 never does.
func staleTypeRead(respond func(string, map[string]any) []map[string]any, nth int) func(string, map[string]any) []map[string]any {
	var mu sync.Mutex
	before, reads, converted := "", 0, false
	return func(cmdlet string, params map[string]any) []map[string]any {
		out := respond(cmdlet, params)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case cmdlet == "Set-Mailbox" && params["Type"] != nil:
			converted, reads = true, 0
		case cmdlet == "Get-Mailbox" && converted && len(out) == 1:
			if reads++; reads == nth {
				out[0]["RecipientTypeDetails"] = before
			}
		case (cmdlet == "Get-Mailbox" || cmdlet == "New-Mailbox") && len(out) == 1:
			before, _ = out[0]["RecipientTypeDetails"].(string)
		}
		return out
	}
}

// readsAfterLastSet counts the Get-Mailbox calls after the last Set-Mailbox.
func readsAfterLastSet(calls []fakeCall) int {
	n := 0
	for _, c := range calls {
		switch c.Cmdlet {
		case "Set-Mailbox":
			n = 0
		case "Get-Mailbox":
			n++
		}
	}
	return n
}

var sharedMailbox = map[string]attr.Value{
	"name":         types.StringValue("example-shared"),
	"display_name": types.StringValue("Example Shared"),
	"shared":       types.BoolValue(true),
}

func withType(set map[string]attr.Value, t string) map[string]attr.Value {
	out := map[string]attr.Value{"type": types.StringValue(t)}
	for k, v := range set {
		out[k] = v
	}
	return out
}

// #51: after Set-Mailbox -Type, reads flip between the old and the new type
// for a while. Update waits for four consecutive reads of the new type, so a
// stale read in between starts the count again: new, old, then four new.
func TestMailboxTypeChangeRidesOutAStaleRead(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, staleTypeRead(fakeMailbox(), 2))
	r := &mailboxResource{client: c}
	created := runCreate(t, r, sharedMailbox)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	resp := runUpdate(t, r, created.State, withType(sharedMailbox, "Room"))
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	calls := fake.Calls()
	if got := readsAfterLastSet(calls); got != 6 {
		t.Errorf("want 6 reads after Set-Mailbox -Type (new, stale, four new), got %d: %s", got, cmdlets(calls))
	}
	var state mailboxModel
	if d := resp.State.Get(context.Background(), &state); d.HasError() {
		t.Fatal(d)
	}
	if state.Type.ValueString() != "Room" {
		t.Errorf("state type = %v, want Room", state.Type)
	}
}

// An update that leaves the type alone waits for the usual two reads.
func TestMailboxUpdateWithoutTypeChangeKeepsTwoReads(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeMailbox())
	r := &mailboxResource{client: c}
	created := runCreate(t, r, sharedMailbox)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	set := map[string]attr.Value{"hidden_from_address_lists_enabled": types.BoolValue(true)}
	for k, v := range sharedMailbox {
		set[k] = v
	}
	if resp := runUpdate(t, r, created.State, set); resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := readsAfterLastSet(fake.Calls()); got != 2 {
		t.Errorf("want 2 reads after a Set-Mailbox without -Type, got %d", got)
	}
}

// Create sends a configured type with its follow-up Set-Mailbox, so the
// read-back after it needs the four reads too.
func TestMailboxCreateSettlesTheTypeItSent(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeMailbox())
	resp := runCreate(t, &mailboxResource{client: c}, withType(sharedMailbox, "Shared"))
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 0 {
		t.Fatal(resp.Diagnostics)
	}
	calls := fake.Calls()
	if len(calls) < 2 || calls[1].Cmdlet != "Set-Mailbox" || calls[1].Params["Type"] != "Shared" {
		t.Fatalf("want the follow-up Set-Mailbox -Type Shared right after New-Mailbox, got %s", cmdlets(calls))
	}
	if got := readsAfterLastSet(calls); got != 4 {
		t.Errorf("want 4 reads after the follow-up, got %d: %s", got, cmdlets(calls))
	}
}

// A create without a configured type sends no -Type and reads once.
func TestMailboxCreateWithoutTypeReadsOnce(t *testing.T) {
	t.Parallel()
	c, fake := newFakeClient(t, fakeMailbox())
	if resp := runCreate(t, &mailboxResource{client: c}, sharedMailbox); resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := cmdlets(fake.Calls()); got != "New-Mailbox Get-Mailbox" {
		t.Errorf("want New-Mailbox and one read, got %s", got)
	}
}
