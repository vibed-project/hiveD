package gateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/gateway"
)

const running = `"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"`

func withPolicy(spec string) string {
	return `{` + running + `,"policy":{"policies":[{"name":"p","spec":` + spec + `}]}}`
}

// The Scheduler refuses a Run whose model a Policy denies. The Gateway checks
// again where the model is used, from the copy stored with the Run.
func TestAPolicyDeniesTheModel(t *testing.T) {
	h := newHarness(t, nil, "")
	h.setStatus("r1", withPolicy(`{"models":{"allow":[{"provider":"other"}]}}`))
	r := h.call(h.token("r1", 1), hello)
	h.expect(r, 403, gateway.CodeModelNotAllowed)
	if !strings.Contains(r.message, `Policy "p": does not allow the model p/small`) || h.provider.calls() != 0 {
		t.Fatalf("%+v, provider calls %d", r, h.provider.calls())
	}
	events, err := h.store.ListEvents(context.Background(), "acme", "r1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "PolicyDenied" {
		t.Fatalf("events = %v", events)
	}
	var payload map[string]any
	if err := json.Unmarshal(events[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["what"] != "model" || payload["subject"] != "p/small" || payload["policy"] != "p" {
		t.Fatalf("payload = %v", payload)
	}

	// The other Run has no Policy and is not affected.
	h.expect(h.call(h.token("r2", 1), hello), 200, "")
}

// An AgentVersion without a token limit gets the Policy's ceiling.
func TestAPolicyCeilingIsTheTokenBudget(t *testing.T) {
	h := newHarness(t, nil, "")
	h.setStatus("r1", withPolicy(`{"limits":{"maxTokens":"50"}}`))
	h.provider.usage = &gateway.TokenCount{Input: 30, Output: 30, Total: 60}
	tok := h.token("r1", 1)
	h.expect(h.call(tok, hello), 200, "")
	if got := h.provider.last(t)["max_tokens"]; got != float64(50) {
		t.Fatalf("cap = %v, want the ceiling of 50", got)
	}
	h.expect(h.call(tok, hello), 403, gateway.CodeBudgetExhausted)
}

// pdp answers every AuthZEN evaluation with decision, and keeps what it was
// asked.
func pdp(t *testing.T, decision bool) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var asked []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked = append(asked, body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"decision": decision, "context": map[string]any{"reason": "this model is retired"}})
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

func withPDP(t *testing.T, url string) func(*gateway.Config) {
	return func(c *gateway.Config) {
		n, err := authz.NewNarrowed(authz.PDPConfig{URL: url, Name: "central"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.Authorizer = n
	}
}

// TestAPDPDeniesTheModel: a PDP narrows the model a Policy allows, and the
// denial names it.
func TestAPDPDeniesTheModel(t *testing.T) {
	srv, asked := pdp(t, false)
	h := newHarness(t, nil, "", withPDP(t, srv.URL))
	r := h.call(h.token("r1", 1), hello)
	h.expect(r, 403, gateway.CodeModelNotAllowed)
	if !strings.Contains(r.message, "pdp:central") || !strings.Contains(r.message, "this model is retired") || h.provider.calls() != 0 {
		t.Fatalf("%+v, provider calls %d", r, h.provider.calls())
	}
	events, err := h.store.ListEvents(context.Background(), "acme", "r1", 0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %v, %v", events, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(events[0].Payload, &payload); err != nil || payload["policy"] != "pdp:central" || payload["what"] != "model" {
		t.Fatalf("PolicyDenied = %v, %v", payload, err)
	}
	if len(*asked) != 1 || (*asked)[0]["action"].(map[string]any)["name"] != "model.call" ||
		(*asked)[0]["resource"].(map[string]any)["id"] != "p/small" {
		t.Fatalf("asked = %v", *asked)
	}
}

func TestAnUnreachablePDPDeniesTheModel(t *testing.T) {
	srv, _ := pdp(t, true)
	url := srv.URL
	srv.Close()
	h := newHarness(t, nil, "", withPDP(t, url))
	h.expect(h.call(h.token("r1", 1), hello), 403, gateway.CodeModelNotAllowed)
	if h.provider.calls() != 0 {
		t.Fatal("the provider was called with the PDP down")
	}
}

func TestAPDPThatAllowsChangesNothing(t *testing.T) {
	srv, _ := pdp(t, true)
	h := newHarness(t, nil, "", withPDP(t, srv.URL))
	h.expect(h.call(h.token("r1", 1), hello), 200, "")
	// A Policy's denial stands, and the PDP is not asked.
	srv2, asked := pdp(t, true)
	h2 := newHarness(t, nil, "", withPDP(t, srv2.URL))
	h2.setStatus("r1", withPolicy(`{"models":{"allow":[{"provider":"other"}]}}`))
	h2.expect(h2.call(h2.token("r1", 1), hello), 403, gateway.CodeModelNotAllowed)
	if len(*asked) != 0 {
		t.Fatalf("the PDP was asked about a model a Policy denies: %v", *asked)
	}
}
