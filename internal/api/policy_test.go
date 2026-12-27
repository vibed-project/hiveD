package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

func TestPolicyHandler_ApplyValidates(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"})
	h := NewPolicyHandler(s)
	ctx := devCtx()

	tool := func(m ...*v1alpha1.ToolMatcher) *v1alpha1.PolicySpec {
		return &v1alpha1.PolicySpec{Tools: &v1alpha1.ToolRules{Deny: m}}
	}
	approval := func(a *v1alpha1.ApprovalRule) *v1alpha1.PolicySpec {
		return &v1alpha1.PolicySpec{Approvals: []*v1alpha1.ApprovalRule{a}}
	}
	tests := []struct {
		name     string
		spec     *v1alpha1.PolicySpec
		wantCode connect.Code
	}{
		{"empty spec", nil, 0},
		{"every section", &v1alpha1.PolicySpec{
			Tools: &v1alpha1.ToolRules{
				Allow: []*v1alpha1.ToolMatcher{{RiskClass: "read"}, {Tool: "docs-search"}},
				Deny:  []*v1alpha1.ToolMatcher{{Tool: "shell"}},
			},
			Models: &v1alpha1.ModelRules{Allow: []*v1alpha1.ModelMatcher{{Provider: "ollama"}, {Provider: "openai", Name: "gpt-5-mini"}}},
			Approvals: []*v1alpha1.ApprovalRule{
				{RiskClass: "destructive", Timeout: durationpb.New(time.Hour)},
				{Tool: "payments", ServerTools: []string{"refund"}},
			},
			Limits: &v1alpha1.PolicyLimits{MaxSteps: 50, MaxTokens: 200000, Timeout: durationpb.New(30 * time.Minute), MaxChildren: 4},
		}, 0},
		{"every risk class", tool(
			&v1alpha1.ToolMatcher{RiskClass: "read"}, &v1alpha1.ToolMatcher{RiskClass: "write"},
			&v1alpha1.ToolMatcher{RiskClass: "destructive"}, &v1alpha1.ToolMatcher{RiskClass: "external-money"},
		), 0},
		{"unknown risk class", tool(&v1alpha1.ToolMatcher{RiskClass: "scary"}), connect.CodeInvalidArgument},
		{"empty tool matcher", tool(&v1alpha1.ToolMatcher{}), connect.CodeInvalidArgument},
		{"tool and risk class", tool(&v1alpha1.ToolMatcher{Tool: "shell", RiskClass: "write"}), connect.CodeInvalidArgument},
		{"server tools with risk class", tool(&v1alpha1.ToolMatcher{RiskClass: "write", ServerTools: []string{"x"}}), connect.CodeInvalidArgument},
		{"empty server tool", tool(&v1alpha1.ToolMatcher{Tool: "shell", ServerTools: []string{""}}), connect.CodeInvalidArgument},
		{"invalid tool name", tool(&v1alpha1.ToolMatcher{Tool: "Shell"}), connect.CodeInvalidArgument},
		{"bad matcher in allow", &v1alpha1.PolicySpec{Tools: &v1alpha1.ToolRules{Allow: []*v1alpha1.ToolMatcher{{}}}}, connect.CodeInvalidArgument},
		{"model without provider", &v1alpha1.PolicySpec{Models: &v1alpha1.ModelRules{Deny: []*v1alpha1.ModelMatcher{{Name: "gpt-5"}}}}, connect.CodeInvalidArgument},
		{"model without provider in allow", &v1alpha1.PolicySpec{Models: &v1alpha1.ModelRules{Allow: []*v1alpha1.ModelMatcher{{}}}}, connect.CodeInvalidArgument},
		{"approval without matcher", approval(&v1alpha1.ApprovalRule{Timeout: durationpb.New(time.Hour)}), connect.CodeInvalidArgument},
		{"approval with unknown risk class", approval(&v1alpha1.ApprovalRule{RiskClass: "money"}), connect.CodeInvalidArgument},
		{"approval timeout at the cap", approval(&v1alpha1.ApprovalRule{RiskClass: "write", Timeout: durationpb.New(24 * time.Hour)}), 0},
		{"approval timeout over the cap", approval(&v1alpha1.ApprovalRule{RiskClass: "write", Timeout: durationpb.New(24*time.Hour + time.Second)}), connect.CodeInvalidArgument},
		{"approval timeout zero", approval(&v1alpha1.ApprovalRule{RiskClass: "write", Timeout: durationpb.New(0)}), connect.CodeInvalidArgument},
		{"approval timeout negative", approval(&v1alpha1.ApprovalRule{RiskClass: "write", Timeout: durationpb.New(-time.Second)}), connect.CodeInvalidArgument},
		{"negative max steps", &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{MaxSteps: -1}}, connect.CodeInvalidArgument},
		{"negative max tokens", &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{MaxTokens: -1}}, connect.CodeInvalidArgument},
		{"negative max children", &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{MaxChildren: -1}}, connect.CodeInvalidArgument},
		{"zero limits timeout", &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{Timeout: durationpb.New(0)}}, connect.CodeInvalidArgument},
		{"zero limits mean no ceiling", &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{}}, 0},
		{"egress rules", egressPolicy([]string{"api.example.com", "*.example.org"}, []string{"admin.example.org"}), 0},
		{"egress host with a port", egressPolicy([]string{"api.example.com:443"}, nil), connect.CodeInvalidArgument},
		{"egress wildcard over a top-level domain", egressPolicy([]string{"*.com"}, nil), connect.CodeInvalidArgument},
		{"egress host in upper case", egressPolicy(nil, []string{"Evil.com"}), connect.CodeInvalidArgument},
		{"egress host listed twice", egressPolicy([]string{"a.example.com", "a.example.com"}, nil), connect.CodeInvalidArgument},
		{"egress URL", egressPolicy([]string{"https://api.example.com"}, nil), connect.CodeInvalidArgument},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.Apply(ctx, connect.NewRequest(&v1alpha1.ApplyPolicyRequest{
				Object: &v1alpha1.Policy{
					Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: fmt.Sprintf("policy-%d", i)},
					Spec:     tc.spec,
				},
			}))
			requireCode(t, err, tc.wantCode)
		})
	}
}

func TestPolicyHandler_ApplyGetListUpdate(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme", "other"})
	h := NewPolicyHandler(s)
	ctx := devCtx()

	apply := func(colony string, maxSteps int64) *v1alpha1.Policy {
		t.Helper()
		resp, err := h.Apply(ctx, connect.NewRequest(&v1alpha1.ApplyPolicyRequest{Object: &v1alpha1.Policy{
			Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: "careful"},
			Spec:     &v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{MaxSteps: maxSteps}},
		}}))
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		return resp.Msg
	}
	if got := apply("acme", 10).GetMetadata().GetGeneration(); got != 1 {
		t.Fatalf("generation = %d, want 1", got)
	}
	apply("other", 99)
	// A Policy is mutable: a changed spec is a new generation.
	if got := apply("acme", 20).GetMetadata().GetGeneration(); got != 2 {
		t.Fatalf("generation after a change = %d, want 2", got)
	}

	got, err := h.Get(ctx, connect.NewRequest(&v1alpha1.GetPolicyRequest{Colony: "acme", Name: "careful"}))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Msg.GetSpec().GetLimits().GetMaxSteps() != 20 {
		t.Fatalf("max steps = %d, want 20", got.Msg.GetSpec().GetLimits().GetMaxSteps())
	}
	list, err := h.List(ctx, connect.NewRequest(&v1alpha1.ListPoliciesRequest{Options: &v1alpha1.ListOptions{Colony: "acme"}}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list.Msg.Items) != 1 || list.Msg.Items[0].GetSpec().GetLimits().GetMaxSteps() != 20 {
		t.Fatalf("List = %v, want acme's one Policy", list.Msg.Items)
	}
	if _, err := h.Get(ctx, connect.NewRequest(&v1alpha1.GetPolicyRequest{Colony: "acme", Name: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Get missing: err = %v, want NotFound", err)
	}
}

func TestPolicyHandler_ApplyNeedsColony(t *testing.T) {
	h := NewPolicyHandler(store.NewMemoryStore())
	_, err := h.Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyPolicyRequest{Object: &v1alpha1.Policy{
		Metadata: &v1alpha1.ObjectMeta{Colony: "nowhere", Name: "careful"},
	}}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
}

// An AgentVersion cannot change later, so the Policies it names must exist
// when it is applied. A Colony may name one that does not exist yet.
func TestPolicyReferences(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme", "other"}, "bot")
	ctx := devCtx()
	if _, err := NewPolicyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyPolicyRequest{Object: &v1alpha1.Policy{
		Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "careful"},
	}})); err != nil {
		t.Fatalf("Apply Policy: %v", err)
	}

	version := func(colony, name string, policies ...string) error {
		_, err := NewAgentVersionHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{Object: &v1alpha1.AgentVersion{
			Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: name},
			Spec:     &v1alpha1.AgentVersionSpec{Agent: "bot", Version: name, Policies: policies},
		}}))
		return err
	}
	colony := func(name string, policies ...string) error {
		_, err := NewColonyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyColonyRequest{Object: &v1alpha1.Colony{
			Metadata: &v1alpha1.ObjectMeta{Name: name},
			Spec:     &v1alpha1.ColonySpec{Policies: policies},
		}}))
		return err
	}
	tests := []struct {
		name     string
		err      error
		wantCode connect.Code
	}{
		{"version names an existing Policy", version("acme", "v1", "careful"), 0},
		{"version names a missing Policy", version("acme", "v2", "careful", "missing"), connect.CodeFailedPrecondition},
		{"version names another colony's Policy", version("other", "v3", "careful"), connect.CodeFailedPrecondition},
		{"version names a Policy twice", version("acme", "v4", "careful", "careful"), connect.CodeInvalidArgument},
		{"version names an invalid Policy", version("acme", "v5", "Careful"), connect.CodeInvalidArgument},
		{"colony names an existing Policy", colony("acme", "careful"), 0},
		{"colony names a missing Policy", colony("acme", "careful", "later"), 0},
		{"colony names a Policy twice", colony("acme", "later", "later"), connect.CodeInvalidArgument},
		{"colony names an invalid Policy", colony("acme", "not valid"), connect.CodeInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requireCode(t, tc.err, tc.wantCode)
		})
	}
}

// requireCode fails unless err carries want, where 0 means no error.
func requireCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if want == 0 {
		if err != nil {
			t.Fatalf("err = %v, want none", err)
		}
		return
	}
	if connect.CodeOf(err) != want {
		t.Fatalf("err = %v, want code %v", err, want)
	}
}

// The risk class set is closed (ADR-0009). An empty one is allowed.
func TestToolRiskClassIsAClosedSet(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"})
	h := NewToolHandler(s)
	for i, tc := range []struct {
		class string
		want  connect.Code
	}{
		{"", 0}, {"read", 0}, {"write", 0}, {"destructive", 0}, {"external-money", 0},
		{"Read", connect.CodeInvalidArgument}, {"dangerous", connect.CodeInvalidArgument}, {"external_money", connect.CodeInvalidArgument},
	} {
		t.Run(tc.class, func(t *testing.T) {
			_, err := h.Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyToolRequest{Object: &v1alpha1.Tool{
				Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: fmt.Sprintf("t%d", i)},
				Spec:     &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_MCP, Endpoint: "http://x/mcp", RiskClass: tc.class},
			}}))
			requireCode(t, err, tc.want)
		})
	}
}

// An AgentVersion that no Run of could ever pass its Policies is refused at
// apply, judged by the Policies that exist then.
func egressPolicy(allow, deny []string) *v1alpha1.PolicySpec {
	return &v1alpha1.PolicySpec{Egress: &v1alpha1.EgressRules{Allow: allow, Deny: deny}}
}

func TestAgentVersionApplyChecksItsPolicies(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"}, "bot")
	ctx := devCtx()
	policies := NewPolicyHandler(s)
	for name, spec := range map[string]*v1alpha1.PolicySpec{
		"ollama-only": {Models: &v1alpha1.ModelRules{Allow: []*v1alpha1.ModelMatcher{{Provider: "ollama"}}}},
		"short":       {Limits: &v1alpha1.PolicyLimits{MaxSteps: 10, Timeout: durationpb.New(time.Minute)}},
		"net":         {Egress: &v1alpha1.EgressRules{Allow: []string{"*.example.com"}, Deny: []string{"admin.example.com"}}},
	} {
		if _, err := policies.Apply(ctx, connect.NewRequest(&v1alpha1.ApplyPolicyRequest{Object: &v1alpha1.Policy{
			Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: name}, Spec: spec,
		}})); err != nil {
			t.Fatal(err)
		}
	}
	// The Colony names one that exists and one that does not yet.
	if _, err := NewColonyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyColonyRequest{Object: &v1alpha1.Colony{
		Metadata: &v1alpha1.ObjectMeta{Name: "acme"}, Spec: &v1alpha1.ColonySpec{Policies: []string{"ollama-only", "later"}},
	}})); err != nil {
		t.Fatal(err)
	}

	model := func(provider string) *v1alpha1.ModelSpec { return &v1alpha1.ModelSpec{Provider: provider, Name: "m"} }
	for i, tc := range []struct {
		name     string
		spec     *v1alpha1.AgentVersionSpec
		want     connect.Code
		mentions string
	}{
		{"allowed model", &v1alpha1.AgentVersionSpec{Model: model("ollama")}, 0, ""},
		{"no model", &v1alpha1.AgentVersionSpec{}, 0, ""},
		{"model the Colony's Policy denies", &v1alpha1.AgentVersionSpec{Model: model("openai")}, connect.CodeFailedPrecondition, `Policy "ollama-only"`},
		{"limits within its own Policy", &v1alpha1.AgentVersionSpec{Policies: []string{"short"},
			Limits: &v1alpha1.LimitsSpec{MaxSteps: 10, Timeout: durationpb.New(time.Minute)}}, 0, ""},
		{"steps over its own Policy", &v1alpha1.AgentVersionSpec{Policies: []string{"short"},
			Limits: &v1alpha1.LimitsSpec{MaxSteps: 11}}, connect.CodeFailedPrecondition, "max_steps 11"},
		{"timeout over its own Policy", &v1alpha1.AgentVersionSpec{Policies: []string{"short"},
			Limits: &v1alpha1.LimitsSpec{Timeout: durationpb.New(time.Hour)}}, connect.CodeFailedPrecondition, "limits.timeout"},
		// No Policy allows it yet: one may be added before a Run, so the
		// check when a Run is scheduled decides.
		{"egress no Policy mentions", &v1alpha1.AgentVersionSpec{Runtime: &v1alpha1.RuntimeSpec{Egress: []string{"api.other.org"}}}, 0, ""},
		{"egress its own Policy allows", &v1alpha1.AgentVersionSpec{Policies: []string{"net"},
			Runtime: &v1alpha1.RuntimeSpec{Egress: []string{"api.example.com"}}}, 0, ""},
		{"egress its own Policy does not allow", &v1alpha1.AgentVersionSpec{Policies: []string{"net"},
			Runtime: &v1alpha1.RuntimeSpec{Egress: []string{"api.other.org"}}}, connect.CodeFailedPrecondition, "does not allow egress"},
		{"egress its own Policy denies", &v1alpha1.AgentVersionSpec{Policies: []string{"net"},
			Runtime: &v1alpha1.RuntimeSpec{Egress: []string{"admin.example.com"}}}, connect.CodeFailedPrecondition, "denies egress"},
		{"egress host with a port", &v1alpha1.AgentVersionSpec{Runtime: &v1alpha1.RuntimeSpec{Egress: []string{"api.example.com:443"}}},
			connect.CodeInvalidArgument, "spec.runtime.egress[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Agent = "bot"
			_, err := NewAgentVersionHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{Object: &v1alpha1.AgentVersion{
				Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: fmt.Sprintf("v%d", i)}, Spec: tc.spec,
			}}))
			requireCode(t, err, tc.want)
			if tc.mentions != "" && !strings.Contains(err.Error(), tc.mentions) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.mentions)
			}
		})
	}
}

// Re-applying an AgentVersion that is stored with the same spec is a no-op
// success (an invariant), even when a Policy created since would refuse it
// as new. A different spec under the same name is still refused.
func TestReapplyingAnAgentVersionIgnoresLaterPolicies(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"}, "bot")
	ctx := devCtx()
	av := func(provider string) *connect.Request[v1alpha1.ApplyAgentVersionRequest] {
		return connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{Object: &v1alpha1.AgentVersion{
			Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "v1"},
			Spec:     &v1alpha1.AgentVersionSpec{Agent: "bot", Model: &v1alpha1.ModelSpec{Provider: provider, Name: "m"}},
		}})
	}
	if _, err := NewAgentVersionHandler(s).Apply(ctx, av("openai")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewColonyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyColonyRequest{Object: &v1alpha1.Colony{
		Metadata: &v1alpha1.ObjectMeta{Name: "acme"}, Spec: &v1alpha1.ColonySpec{Policies: []string{"ollama-only"}},
	}})); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPolicyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyPolicyRequest{Object: &v1alpha1.Policy{
		Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "ollama-only"},
		Spec:     &v1alpha1.PolicySpec{Models: &v1alpha1.ModelRules{Allow: []*v1alpha1.ModelMatcher{{Provider: "ollama"}}}},
	}})); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAgentVersionHandler(s).Apply(ctx, av("openai")); err != nil {
		t.Fatalf("re-apply of the stored spec: %v", err)
	}
	_, err := NewAgentVersionHandler(s).Apply(ctx, av("ollama"))
	requireCode(t, err, connect.CodeFailedPrecondition)
}
