package scheduler_test

import (
	"context"
	"encoding/json"
	"testing"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
)

// TestEveryTokenOfARunCarriesOnBehalfOf: the Agent's binding reaches the
// bootstrap token, the Run token and the RunScheduled Event.
func TestEveryTokenOfARunCarriesOnBehalfOf(t *testing.T) {
	alice := identity.Person{Issuer: "https://id.example.com", Subject: "alice-sub"}
	h := newHarness(t)
	h.apply("Agent", "acme", "bot", &v1alpha1.AgentSpec{OnBehalfOf: &v1alpha1.Person{Issuer: alice.Issuer, Subject: alice.Subject}})
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.tick()
	d := h.droneIn("r1", 1)

	verify := func(what, token string) {
		t.Helper()
		p, err := h.verifier.Verify(context.Background(), token)
		if err != nil {
			t.Fatalf("%s token: %v", what, err)
		}
		if p.OnBehalfOf != alice {
			t.Fatalf("%s token acts for %+v, want %+v", what, p.OnBehalfOf, alice)
		}
	}
	verify("bootstrap", d.token)
	verify("run", d.mustBootstrap().IdentityToken)

	list, err := h.store.ListEvents(context.Background(), "acme", "r1", 0, 10)
	if err != nil || len(list) == 0 || list[0].Type != "RunScheduled" {
		t.Fatalf("events = %v, %v", list, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(list[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["on_behalf_of"] != alice.Subject || payload["on_behalf_of_iss"] != alice.Issuer {
		t.Fatalf("RunScheduled payload = %v", payload)
	}
}

// TestARunForNobodyCarriesNoClaim: the default, an unbound Agent, is as before.
func TestARunForNobodyCarriesNoClaim(t *testing.T) {
	h, d := started(t)
	for what, token := range map[string]string{"bootstrap": d.token, "run": d.mustBootstrap().IdentityToken} {
		p, err := h.verifier.Verify(context.Background(), token)
		if err != nil || !p.OnBehalfOf.IsZero() {
			t.Fatalf("%s token: %+v, %v", what, p, err)
		}
	}
	list, err := h.store.ListEvents(context.Background(), "acme", "r1", 0, 1)
	if err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(list[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["on_behalf_of"]; ok {
		t.Fatalf("RunScheduled payload = %v", payload)
	}
}
