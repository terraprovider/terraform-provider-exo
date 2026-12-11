package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/terraprovider/go-exoscc/adminapi"
	"github.com/terraprovider/go-exoscc/exo"
	"github.com/terraprovider/terraform-provider-exo/internal/clients"
)

// fakeCall is one cmdlet invocation received by a fake Admin API.
type fakeCall struct {
	Cmdlet string
	Params map[string]any
}

// fakeError is a cmdlet error of a fake Admin API: HTTP 400 with the message
// and, when Type is set, the exception type, as the Admin API reports them.
type fakeError struct{ Type, Message string }

// groupManagerError is what Exchange answers a caller who is no manager of the
// group and did not send -BypassSecurityGroupManagerCheck.
var groupManagerError = &fakeError{
	Type:    "Microsoft.Exchange.Configuration.Tasks.OperationRequiresGroupManagerException",
	Message: "You don't have sufficient permissions. This operation can only be performed by a manager of the group.",
}

// fakeAdminAPI serves InvokeCommand from respond and records every call.
type fakeAdminAPI struct {
	mu    sync.Mutex
	calls []fakeCall
	fail  map[string]string
	deny  func(cmdlet string, params map[string]any) *fakeError
}

// FailCmdlet makes every later call of cmdlet fail with HTTP 400 and message.
func (f *fakeAdminAPI) FailCmdlet(cmdlet, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail == nil {
		f.fail = map[string]string{}
	}
	f.fail[cmdlet] = message
}

// PassCmdlet ends what FailCmdlet set up for cmdlet.
func (f *fakeAdminAPI) PassCmdlet(cmdlet string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.fail, cmdlet)
}

// DenyWhen makes the fake answer a call with the error deny returns for it;
// nil lets the call through.
func (f *fakeAdminAPI) DenyWhen(deny func(cmdlet string, params map[string]any) *fakeError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny = deny
}

// RequireGroupManager makes the fake treat the caller as no manager of any
// group: each of cmdlets fails with groupManagerError unless it carries
// -BypassSecurityGroupManagerCheck.
func (f *fakeAdminAPI) RequireGroupManager(cmdlets ...string) {
	f.DenyWhen(func(cmdlet string, params map[string]any) *fakeError {
		for _, c := range cmdlets {
			if c == cmdlet && params["BypassSecurityGroupManagerCheck"] != true {
				return groupManagerError
			}
		}
		return nil
	})
}

// failure returns the error the fake answers the call with, or nil.
func (f *fakeAdminAPI) failure(cmdlet string, params map[string]any) *fakeError {
	f.mu.Lock()
	defer f.mu.Unlock()
	if message, failed := f.fail[cmdlet]; failed {
		return &fakeError{Message: message}
	}
	if f.deny != nil {
		return f.deny(cmdlet, params)
	}
	return nil
}

// body renders the error as the Admin API does: the cmdlet's exception is a
// JSON document inside error.details[].message.
func (e *fakeError) body() map[string]any {
	if e.Type == "" {
		return map[string]any{"error": map[string]any{"code": "BadRequest", "message": e.Message}}
	}
	detail, _ := json.Marshal(map[string]any{"Message": e.Message, "TypeName": e.Type})
	return map[string]any{"error": map[string]any{
		"code": "BadRequest", "message": "Error executing cmdlet",
		"details": []map[string]any{{"code": "Context", "message": string(detail)}},
	}}
}

func (f *fakeAdminAPI) Calls() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

// newFakeClient returns a client whose Admin API answers each cmdlet with respond's objects.
func newFakeClient(t *testing.T, respond func(cmdlet string, params map[string]any) []map[string]any) (*clients.Client, *fakeAdminAPI) {
	t.Helper()
	fake := &fakeAdminAPI{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CmdletInput struct {
				CmdletName string
				Parameters map[string]any
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		in := body.CmdletInput
		fake.mu.Lock()
		fake.calls = append(fake.calls, fakeCall{in.CmdletName, in.Parameters})
		fake.mu.Unlock()
		if e := fake.failure(in.CmdletName, in.Parameters); e != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(e.body())
			return
		}
		value := respond(in.CmdletName, in.Parameters)
		if value == nil {
			value = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"value": value})
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := adminapi.New(adminapi.Options{
		Cloud:      adminapi.Cloud{Name: "EXO", BaseHost: u.Host, Resource: "https://fake"},
		TenantID:   "00000000-0000-0000-0000-000000000000",
		Tokens:     adminapi.StaticTokenProvider("fake"),
		HTTPClient: srv.Client(),
		NoRetry:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &clients.Client{Admin: admin, EXO: exo.New(admin)}, fake
}
