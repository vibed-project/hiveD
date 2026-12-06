package scheduler_test

import (
	"context"
	"strings"
	"testing"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/scheduler"
)

func TestModelAndLimitChecksBeforeACellIsStarted(t *testing.T) {
	model := func(provider, name string) func(*v1alpha1.AgentVersionSpec) {
		return func(v *v1alpha1.AgentVersionSpec) { v.Model = &v1alpha1.ModelSpec{Provider: provider, Name: name} }
	}
	for _, tc := range []struct {
		name      string
		providers []string
		change    func(*v1alpha1.AgentVersionSpec)
		failure   string
	}{
		{name: "configured provider", providers: []string{"fake", "openai"}, change: model("openai", "m")},
		{name: "no model", providers: []string{"fake"}, change: func(*v1alpha1.AgentVersionSpec) {}},
		{name: "no gateway, nothing to check", change: model("anything", "m")},
		{name: "unknown provider", providers: []string{"fake"}, change: model("openai", "m"), failure: `provider "openai" is not configured`},
		{name: "no provider", providers: []string{"fake"}, change: model("", "m"), failure: "not configured"},
		{name: "no model name", providers: []string{"fake"}, change: model("fake", ""), failure: "model.name is required"},
		// Stored before apply refused them.
		{name: "cost limit", change: func(v *v1alpha1.AgentVersionSpec) { v.Limits = &v1alpha1.LimitsSpec{MaxCost: "1"} }, failure: "max_cost is not supported"},
		{name: "negative tokens", change: func(v *v1alpha1.AgentVersionSpec) { v.Limits = &v1alpha1.LimitsSpec{MaxTokens: -1} }, failure: "must not be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.apply("AgentVersion", "acme", "bot-v1", version(tc.change))
			h.newRun("r1")
			s, err := scheduler.New(context.Background(), scheduler.Config{KeeperURL: keeperURL, ModelProviders: tc.providers, Now: h.clock.Now},
				h.store, h.store, h.exec, h.issuer, quiet())
			if err != nil {
				t.Fatal(err)
			}
			h.sched = s
			h.tick()
			if tc.failure == "" {
				h.expect("r1", scheduling, 1)
				return
			}
			status := h.expect("r1", failed, 0)
			if !strings.Contains(status.Message, tc.failure) || h.exec.provisions != 0 {
				t.Fatalf("message %q after %d provisions", status.Message, h.exec.provisions)
			}
		})
	}
}

// With a gateway, the Keeper counts tokens. What a Drone claims is ignored.
func TestDroneTokenClaimsAreIgnoredWithAGateway(t *testing.T) {
	h, d := started(t)
	h.drones.WithModelGateway("http://keeper:8080/v1")
	boot := d.mustBootstrap()
	if boot.Manifest.ModelGatewayUrl != "http://keeper:8080/v1" {
		t.Fatalf("gateway url = %q", boot.Manifest.ModelGatewayUrl)
	}
	d.mustHeartbeat(500, "c")
	s := h.expect("r1", running, 1)
	if s.Tokens != nil || s.Steps != 500 || s.Checkpoint != "c" {
		t.Fatalf("status = %v", s)
	}
	if err := d.finish(succeeded, "x"); err != nil {
		t.Fatal(err)
	}
	if s = h.expect("r1", succeeded, 1); s.Tokens != nil {
		t.Fatalf("tokens = %v", s.Tokens)
	}
}

func TestWithoutAGatewayNoURLIsGiven(t *testing.T) {
	_, d := started(t)
	if url := d.mustBootstrap().Manifest.ModelGatewayUrl; url != "" {
		t.Fatalf("gateway url = %q", url)
	}
}

func TestTheManifestSaysWhereTheToolBrokerIsAndListsNoTools(t *testing.T) {
	h, d := started(t)
	h.drones.WithToolBroker("http://keeper:8080")
	boot := d.mustBootstrap()
	if boot.Manifest.ToolBrokerUrl != "http://keeper:8080" {
		t.Fatalf("tool broker url = %q", boot.Manifest.ToolBrokerUrl)
	}
	// Tools come from ListRunTools, which a Drone can repeat. Bootstrap
	// succeeds once and must not depend on a tool server being up.
	if len(boot.Manifest.Tools) != 0 {
		t.Fatalf("tools = %v", boot.Manifest.Tools)
	}
}

func TestWithoutABrokerNoToolURLIsGiven(t *testing.T) {
	_, d := started(t)
	if url := d.mustBootstrap().Manifest.ToolBrokerUrl; url != "" {
		t.Fatalf("tool broker url = %q", url)
	}
}
