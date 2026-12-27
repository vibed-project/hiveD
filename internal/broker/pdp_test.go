package broker_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/store"
)

// authzenPDP answers every evaluation with decide(resource id), and counts
// what it is asked.
func authzenPDP(t *testing.T, decide func(resource string) map[string]any) *httptest.Server {
	t.Helper()
	one := func(e map[string]any) map[string]any {
		return decide(e["resource"].(map[string]any)["id"].(string))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if evs, ok := body["evaluations"].([]any); ok {
			var out []any
			for _, e := range evs {
				out = append(out, one(e.(map[string]any)))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"evaluations": out})
			return
		}
		_ = json.NewEncoder(w).Encode(one(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func withPDP(t *testing.T, url string) func(*broker.Config) {
	return func(c *broker.Config) {
		n, err := authz.NewNarrowed(authz.PDPConfig{URL: url, Name: "central"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		c.Authorizer = n
	}
}

// noWrites denies files/write and allows everything else.
func noWrites(resource string) map[string]any {
	if resource == "acme/files/write" {
		return map[string]any{"decision": false, "context": map[string]any{"reason": "writes are frozen"}}
	}
	return map[string]any{"decision": true}
}

// TestAPDPDeniesAToolCall is hiveD#76's: a configured PDP denies a call
// every Policy allows, and the Run sees a denial.
func TestAPDPDeniesAToolCall(t *testing.T) {
	h := newHarness(t, withPDP(t, authzenPDP(t, noWrites).URL))
	_, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "pdp:central") || !strings.Contains(err.Error(), "writes are frozen") {
		t.Fatalf("err = %v, want PermissionDenied naming the PDP and its reason", err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("the tool server was contacted: %v", got)
	}
	denial := policyDenied(t, h)
	if denial["policy"] != "pdp:central" || denial["reason"] != "writes are frozen" || denial["subject"] != "files__write" {
		t.Fatalf("PolicyDenied = %v", denial)
	}
	// What the PDP allows still goes through.
	if res, err := h.call(1, "c2", "files__read", map[string]any{"path": "x"}); err != nil || res.IsError {
		t.Fatalf("allowed call: %v %v", err, res)
	}
}

func TestAPDPNarrowsTheToolsOffered(t *testing.T) {
	h := newHarness(t, withPDP(t, authzenPDP(t, noWrites).URL))
	names := h.toolNames()
	if slices.Contains(names, "files__write") || !slices.Contains(names, "files__read") {
		t.Fatalf("tools = %v", names)
	}
}

// TestAnUnreachablePDPDenies is hiveD#76's other half: no answer is a
// denial, of the listing and of the call.
func TestAnUnreachablePDPDenies(t *testing.T) {
	srv := authzenPDP(t, noWrites)
	url := srv.URL
	srv.Close()
	h := newHarness(t, withPDP(t, url))
	if names := h.toolNames(); slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "files__") }) {
		t.Fatalf("tools offered with the PDP down: %v", names)
	}
	_, err := h.call(1, "c1", "files__read", map[string]any{"path": "x"})
	if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "pdp:central") {
		t.Fatalf("err = %v, want a denial by the PDP", err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("the tool server was contacted: %v", got)
	}
}

func TestAPDPCannotAllowWhatAPolicyDenies(t *testing.T) {
	var asked atomic.Int32
	h := newHarness(t, withPDP(t, authzenPDP(t, func(string) map[string]any {
		asked.Add(1)
		return map[string]any{"decision": true}
	}).URL))
	h.withPolicy(`{"tools":{"deny":[{"tool":"files","serverTools":["write"]}]}}`)
	_, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), `Policy "p"`) {
		t.Fatalf("err = %v, want the Policy's denial", err)
	}
	if asked.Load() != 0 {
		t.Fatalf("the PDP was asked %d times about a call a Policy denies", asked.Load())
	}
}

func TestAPDPCanHoldACallForApproval(t *testing.T) {
	h := newHarness(t, withPDP(t, authzenPDP(t, func(resource string) map[string]any {
		return map[string]any{"decision": true, "context": map[string]any{"approval_required": resource == "acme/files/write"}}
	}).URL))
	res, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetPending() {
		t.Fatalf("answer = %v, want a pending Approval", res)
	}
	as := h.approvals()
	if len(as) != 1 || as[0].Policy != "pdp:central" || as[0].State != store.ApprovalPending {
		t.Fatalf("approvals = %+v", as)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("a held call was sent: %v", got)
	}
}

func policyDenied(t *testing.T, h *harness) map[string]any {
	t.Helper()
	for _, e := range h.events() {
		if e.Type == "PolicyDenied" {
			var p map[string]any
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	t.Fatal("no PolicyDenied")
	return nil
}
