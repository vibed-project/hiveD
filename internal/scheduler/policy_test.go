package scheduler_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

// policyEvents returns the payloads of a Run's PolicyDenied Events.
func (h *harness) policyEvents(run string) []map[string]any {
	h.t.Helper()
	list, err := h.store.ListEvents(context.Background(), "acme", run, 0, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []map[string]any
	for _, e := range list {
		if e.Type != "PolicyDenied" {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func egressRules(allow, deny []string) *v1alpha1.PolicySpec {
	return &v1alpha1.PolicySpec{Egress: &v1alpha1.EgressRules{Allow: allow, Deny: deny}}
}

func wantsEgress(hosts ...string) func(*v1alpha1.AgentVersionSpec) {
	return func(v *v1alpha1.AgentVersionSpec) { v.Runtime.Egress = hosts }
}

func stepsCeiling(steps int64) *v1alpha1.PolicySpec {
	return &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{MaxSteps: steps}}
}

// The Policies are copied into the Run when it is scheduled. Changing a
// Policy later does not reach it, and the Drone gets the limits they leave.
func TestPolicyIsFixedWhenTheRunIsScheduled(t *testing.T) {
	h := newHarness(t)
	h.apply("Colony", "", "acme", &v1alpha1.ColonySpec{Policies: []string{"base"}})
	h.apply("Policy", "acme", "base", stepsCeiling(10))
	h.apply("Policy", "acme", "strict", &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{Timeout: durationpb.New(time.Minute)}})
	h.apply("AgentVersion", "acme", "bot-v1", version(func(v *v1alpha1.AgentVersionSpec) { v.Policies = []string{"strict"} }))
	h.newRun("r1")
	h.tick()

	status := h.expect("r1", scheduling, 1)
	var got []string
	for _, p := range status.GetPolicy().GetPolicies() {
		got = append(got, p.GetSource()+":"+p.GetName())
	}
	if strings.Join(got, ",") != "colony:base,agent-version:strict" {
		t.Fatalf("policies = %v", got)
	}

	h.apply("Policy", "acme", "base", stepsCeiling(1000))
	d := h.droneIn("r1", 1)
	limits := d.mustBootstrap().GetManifest().GetAgentVersion().GetSpec().GetLimits()
	if limits.GetMaxSteps() != 10 || limits.GetTimeout().AsDuration() != time.Minute {
		t.Fatalf("manifest limits = %v, want the ceilings as scheduled: 10 steps and 1m", limits)
	}

	// The time limit is the Policy's, since the AgentVersion sets none.
	h.clock.advance(time.Minute + time.Second)
	h.tick()
	h.expect("r1", timedOut, 1)
}

func TestPolicyRefusesARunItCannotAllow(t *testing.T) {
	model := func(v *v1alpha1.AgentVersionSpec) {
		v.Model = &v1alpha1.ModelSpec{Provider: "openai", Name: "gpt-5"}
	}
	for _, tc := range []struct {
		name     string
		policy   *v1alpha1.PolicySpec
		change   func(*v1alpha1.AgentVersionSpec)
		failure  string
		eventFor string
	}{
		{
			name:     "denied model",
			policy:   &v1alpha1.PolicySpec{Models: &v1alpha1.ModelRules{Deny: []*v1alpha1.ModelMatcher{{Provider: "openai"}}}},
			change:   model,
			failure:  `Policy "rules": denies the model openai/gpt-5`,
			eventFor: "model",
		},
		{
			name:     "model not allowed",
			policy:   &v1alpha1.PolicySpec{Models: &v1alpha1.ModelRules{Allow: []*v1alpha1.ModelMatcher{{Provider: "ollama"}}}},
			change:   model,
			failure:  "does not allow the model openai/gpt-5",
			eventFor: "model",
		},
		{
			name:     "limit over the ceiling",
			policy:   stepsCeiling(10),
			change:   func(v *v1alpha1.AgentVersionSpec) { v.Limits = &v1alpha1.LimitsSpec{MaxSteps: 11} },
			failure:  "limits.max_steps 11 is over its ceiling of 10",
			eventFor: "limit",
		},
		{
			name:     "egress not allowed",
			policy:   egressRules([]string{"api.example.com"}, nil),
			change:   wantsEgress("api.example.com", "evil.example.com"),
			failure:  `Policy "rules": does not allow egress to evil.example.com`,
			eventFor: "egress",
		},
		{
			name:     "egress denied",
			policy:   egressRules([]string{"*.example.com"}, []string{"admin.example.com"}),
			change:   wantsEgress("*.example.com"),
			failure:  "denies egress to *.example.com",
			eventFor: "egress",
		},
		{
			name:    "missing Policy",
			change:  func(v *v1alpha1.AgentVersionSpec) {},
			failure: `Policy "rules" in colony "acme"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.apply("Colony", "", "acme", &v1alpha1.ColonySpec{Policies: []string{"rules"}})
			if tc.policy != nil {
				h.apply("Policy", "acme", "rules", tc.policy)
			}
			h.apply("AgentVersion", "acme", "bot-v1", version(tc.change))
			h.newRun("r1")
			h.tick()
			status := h.expect("r1", failed, 0)
			if !strings.Contains(status.GetMessage(), tc.failure) || h.exec.provisions != 0 {
				t.Fatalf("message %q after %d provisions", status.GetMessage(), h.exec.provisions)
			}
			evs := h.policyEvents("r1")
			if tc.eventFor == "" {
				if len(evs) != 0 {
					t.Fatalf("PolicyDenied events = %v, want none", evs)
				}
				return
			}
			if len(evs) != 1 || evs[0]["what"] != tc.eventFor || evs[0]["policy"] != "rules" {
				t.Fatalf("PolicyDenied events = %v, want one for the %s", evs, tc.eventFor)
			}
		})
	}
}

// A declared tool the policy takes away is recorded once, at scheduling.
func TestDeniedToolsAreRecordedWhenTheRunIsScheduled(t *testing.T) {
	h := newHarness(t)
	h.apply("Tool", "acme", "docs", &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_MCP, Endpoint: "http://docs/mcp", RiskClass: "read"})
	h.apply("Tool", "acme", "shell", &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_MCP, Endpoint: "http://shell/mcp"})
	h.apply("Policy", "acme", "read-only", &v1alpha1.PolicySpec{Tools: &v1alpha1.ToolRules{
		Allow: []*v1alpha1.ToolMatcher{{RiskClass: "read"}},
		Deny:  []*v1alpha1.ToolMatcher{{Tool: "docs", ServerTools: []string{"edit"}}},
	}})
	h.apply("AgentVersion", "acme", "bot-v1", version(func(v *v1alpha1.AgentVersionSpec) {
		v.Policies = []string{"read-only"}
		v.Tools = []*v1alpha1.ToolRef{
			{Name: "docs", Config: map[string]string{"tools": "search, edit"}},
			{Name: "shell", Config: map[string]string{"tools": "run"}},
		}
	}))
	h.newRun("r1")
	h.tick()
	h.expect("r1", scheduling, 1)

	var subjects []string
	for _, e := range h.policyEvents("r1") {
		if e["what"] != "tool" || e["policy"] != "read-only" {
			t.Fatalf("event = %v", e)
		}
		subjects = append(subjects, e["subject"].(string))
	}
	if strings.Join(subjects, ",") != "docs__edit,shell__run" {
		t.Fatalf("denied tools = %v, want docs__edit and shell__run (unclassified counts as destructive)", subjects)
	}
	h.tick()
	if n := len(h.policyEvents("r1")); n != 2 {
		t.Fatalf("%d PolicyDenied events after another pass, want still 2", n)
	}
}

// A child Run is governed by its parent's Policies too, so starting one never
// escapes a rule. A child whose parent is gone fails.
func TestAChildInheritsItsParentsPolicy(t *testing.T) {
	h := newHarness(t)
	h.apply("Policy", "acme", "strict", stepsCeiling(5))
	h.apply("AgentVersion", "acme", "bot-v1", version(func(v *v1alpha1.AgentVersionSpec) { v.Policies = []string{"strict"} }))
	h.newRun("parent")
	h.tick()
	h.expect("parent", scheduling, 1)

	h.newRun("child", func(s *v1alpha1.RunSpec) { s.ParentRunRef = "parent" })
	h.newRun("orphan", func(s *v1alpha1.RunSpec) { s.ParentRunRef = "gone" })
	h.tick()

	child := h.expect("child", scheduling, 1)
	var got []string
	for _, p := range child.GetPolicy().GetPolicies() {
		got = append(got, p.GetSource()+":"+p.GetName())
	}
	if strings.Join(got, ",") != "agent-version:strict,parent:strict" {
		t.Fatalf("child policies = %v", got)
	}
	orphan := h.expect("orphan", failed, 0)
	if !strings.Contains(orphan.GetMessage(), `parent Run "gone" does not exist`) {
		t.Fatalf("orphan message = %q", orphan.GetMessage())
	}
}

// A Run with no Policies anywhere is scheduled as before.
func TestNoPolicyMeansNoRestriction(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.tick()
	status := h.expect("r1", scheduling, 1)
	if len(status.GetPolicy().GetPolicies()) != 0 {
		t.Fatalf("policy = %v, want none", status.GetPolicy())
	}
	if limits := h.droneIn("r1", 1).mustBootstrap().GetManifest().GetAgentVersion().GetSpec().GetLimits(); limits.GetMaxSteps() != 0 {
		t.Fatalf("manifest limits = %v, want the AgentVersion's", limits)
	}
}

// Egress is denied unless a Policy allows it: with no Policy at all, a Run
// that asks for a host fails, and the Event names no Policy.
func TestEgressNeedsAPolicy(t *testing.T) {
	h := newHarness(t)
	h.exec.AcceptEgress()
	h.apply("AgentVersion", "acme", "bot-v1", version(wantsEgress("api.example.com")))
	h.newRun("r1")
	h.tick()
	status := h.expect("r1", failed, 0)
	if !strings.Contains(status.GetMessage(), "no Policy allows egress to api.example.com") || h.exec.provisions != 0 {
		t.Fatalf("message %q after %d provisions", status.GetMessage(), h.exec.provisions)
	}
	evs := h.policyEvents("r1")
	if len(evs) != 1 || evs[0]["what"] != "egress" || evs[0]["subject"] != "api.example.com" || evs[0]["policy"] != "" {
		t.Fatalf("PolicyDenied events = %v", evs)
	}
}

// Granted hosts reach the Executor, on every attempt.
func TestGrantedEgressReachesTheCell(t *testing.T) {
	h := newHarness(t)
	h.exec.AcceptEgress()
	h.apply("Colony", "", "acme", &v1alpha1.ColonySpec{Policies: []string{"net"}})
	h.apply("Policy", "acme", "net", egressRules([]string{"*.example.com"}, nil))
	h.apply("AgentVersion", "acme", "bot-v1", version(wantsEgress("api.example.com", "*.cdn.example.com")))
	h.newRun("r1")
	h.tick()
	h.expect("r1", scheduling, 1)
	spec, err := h.exec.Spec(h.oneCell(1))
	if err != nil || strings.Join(spec.EgressAllow, ",") != "api.example.com,*.cdn.example.com" {
		t.Fatalf("EgressAllow = %v, err %v", spec.EgressAllow, err)
	}
	if evs := h.policyEvents("r1"); len(evs) != 0 {
		t.Fatalf("PolicyDenied events = %v", evs)
	}
}

// An Executor that cannot enforce egress fails a Run that was granted some,
// rather than running it with less or more than it was granted.
func TestGrantedEgressOnAnExecutorWithoutIt(t *testing.T) {
	h := newHarness(t)
	h.apply("Colony", "", "acme", &v1alpha1.ColonySpec{Policies: []string{"net"}})
	h.apply("Policy", "acme", "net", egressRules([]string{"api.example.com"}, nil))
	h.apply("AgentVersion", "acme", "bot-v1", version(wantsEgress("api.example.com")))
	h.newRun("r1")
	h.tick()
	status := h.expect("r1", failed, 1)
	if !strings.Contains(status.GetMessage(), "egress allowlist") {
		t.Fatalf("message = %q", status.GetMessage())
	}
}
