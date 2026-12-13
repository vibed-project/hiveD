package gateway_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
