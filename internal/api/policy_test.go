package api

import (
	"fmt"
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
