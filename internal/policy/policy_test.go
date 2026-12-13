package policy

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

func applied(name string, spec *v1alpha1.PolicySpec) *v1alpha1.AppliedPolicy {
	return &v1alpha1.AppliedPolicy{Name: name, Spec: spec}
}

func effective(ps ...*v1alpha1.AppliedPolicy) *v1alpha1.EffectivePolicy {
	return &v1alpha1.EffectivePolicy{Policies: ps}
}

func toolRules(allow, deny []*v1alpha1.ToolMatcher) *v1alpha1.PolicySpec {
	return &v1alpha1.PolicySpec{Tools: &v1alpha1.ToolRules{Allow: allow, Deny: deny}}
}

func TestCheckTool(t *testing.T) {
	shell := Tool{Name: "shell", RiskClass: RiskDestructive}
	docs := Tool{Name: "docs", ServerTool: "search", RiskClass: RiskRead}
	docsWrite := Tool{Name: "docs", ServerTool: "edit", RiskClass: RiskRead}
	unclassified := Tool{Name: "mystery"}
	tests := []struct {
		name       string
		eff        *v1alpha1.EffectivePolicy
		tool       Tool
		wantPolicy string
	}{
		{"no policy allows", nil, shell, ""},
		{"empty policy allows", effective(applied("p", nil)), shell, ""},
		{"deny by name", effective(applied("p", toolRules(nil, []*v1alpha1.ToolMatcher{{Tool: "shell"}}))), shell, "p"},
		{"deny by risk class", effective(applied("p", toolRules(nil, []*v1alpha1.ToolMatcher{{RiskClass: RiskDestructive}}))), shell, "p"},
		{"deny misses another tool", effective(applied("p", toolRules(nil, []*v1alpha1.ToolMatcher{{Tool: "shell"}}))), docs, ""},
		{"allow list matches", effective(applied("p", toolRules([]*v1alpha1.ToolMatcher{{RiskClass: RiskRead}}, nil))), docs, ""},
		{"allow list misses", effective(applied("p", toolRules([]*v1alpha1.ToolMatcher{{RiskClass: RiskRead}}, nil))), shell, "p"},
		{"deny wins over allow", effective(applied("p", toolRules(
			[]*v1alpha1.ToolMatcher{{Tool: "shell"}}, []*v1alpha1.ToolMatcher{{Tool: "shell"}}))), shell, "p"},
		{"server tools narrow a match", effective(applied("p", toolRules(nil,
			[]*v1alpha1.ToolMatcher{{Tool: "docs", ServerTools: []string{"edit"}}}))), docsWrite, "p"},
		{"server tools leave the others", effective(applied("p", toolRules(nil,
			[]*v1alpha1.ToolMatcher{{Tool: "docs", ServerTools: []string{"edit"}}}))), docs, ""},
		{"server tools never match a local tool", effective(applied("p", toolRules(nil,
			[]*v1alpha1.ToolMatcher{{Tool: "shell", ServerTools: []string{"x"}}}))), shell, ""},
		{"unclassified counts as destructive", effective(applied("p", toolRules(nil,
			[]*v1alpha1.ToolMatcher{{RiskClass: RiskDestructive}}))), unclassified, "p"},
		{"unclassified is not read", effective(applied("p", toolRules(
			[]*v1alpha1.ToolMatcher{{RiskClass: RiskRead}}, nil))), unclassified, "p"},
		{"an unknown stored class counts as destructive", effective(applied("p", toolRules(nil,
			[]*v1alpha1.ToolMatcher{{RiskClass: RiskDestructive}}))), Tool{Name: "x", RiskClass: "scary"}, "p"},
		{"every allow list must match", effective(
			applied("a", toolRules([]*v1alpha1.ToolMatcher{{RiskClass: RiskRead}}, nil)),
			applied("b", toolRules([]*v1alpha1.ToolMatcher{{Tool: "other"}}, nil)),
		), docs, "b"},
		{"a second policy only restricts", effective(
			applied("a", nil),
			applied("b", toolRules(nil, []*v1alpha1.ToolMatcher{{Tool: "docs"}})),
		), docs, "b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := CheckTool(tc.eff, tc.tool)
			got := ""
			if d != nil {
				got = d.Policy
			}
			if got != tc.wantPolicy {
				t.Fatalf("CheckTool = %v, want denial by %q", d, tc.wantPolicy)
			}
		})
	}
}

func TestCheckModel(t *testing.T) {
	models := func(allow, deny []*v1alpha1.ModelMatcher) *v1alpha1.EffectivePolicy {
		return effective(applied("p", &v1alpha1.PolicySpec{Models: &v1alpha1.ModelRules{Allow: allow, Deny: deny}}))
	}
	tests := []struct {
		name         string
		eff          *v1alpha1.EffectivePolicy
		provider, nm string
		wantDenied   bool
	}{
		{"no policy", nil, "openai", "gpt-5", false},
		{"allow by provider", models([]*v1alpha1.ModelMatcher{{Provider: "ollama"}}, nil), "ollama", "qwen3:8b", false},
		{"allow list misses", models([]*v1alpha1.ModelMatcher{{Provider: "ollama"}}, nil), "openai", "gpt-5", true},
		{"allow by exact name", models([]*v1alpha1.ModelMatcher{{Provider: "openai", Name: "gpt-5-mini"}}, nil), "openai", "gpt-5-mini", false},
		{"exact name misses", models([]*v1alpha1.ModelMatcher{{Provider: "openai", Name: "gpt-5-mini"}}, nil), "openai", "gpt-5", true},
		{"deny by provider", models(nil, []*v1alpha1.ModelMatcher{{Provider: "openai"}}), "openai", "gpt-5", true},
		{"deny wins", models([]*v1alpha1.ModelMatcher{{Provider: "openai"}}, []*v1alpha1.ModelMatcher{{Provider: "openai", Name: "gpt-5"}}), "openai", "gpt-5", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if d := CheckModel(tc.eff, tc.provider, tc.nm); (d != nil) != tc.wantDenied {
				t.Fatalf("CheckModel = %v, want denied = %v", d, tc.wantDenied)
			}
		})
	}
}

func limits(steps, tokens int64, timeout time.Duration, children int32) *v1alpha1.PolicySpec {
	l := &v1alpha1.PolicyLimits{MaxSteps: steps, MaxTokens: tokens, MaxChildren: children}
	if timeout > 0 {
		l.Timeout = durationpb.New(timeout)
	}
	return &v1alpha1.PolicySpec{Limits: l}
}

func TestLimits(t *testing.T) {
	eff := effective(
		applied("loose", limits(100, 0, time.Hour, 8)),
		applied("tight", limits(50, 1000, 0, 2)),
	)
	av := func(steps, tokens int64, timeout time.Duration) *v1alpha1.LimitsSpec {
		l := &v1alpha1.LimitsSpec{MaxSteps: steps, MaxTokens: tokens}
		if timeout > 0 {
			l.Timeout = durationpb.New(timeout)
		}
		return l
	}

	t.Run("within the ceilings", func(t *testing.T) {
		if d := CheckLimits(eff, av(50, 1000, time.Hour)); d != nil {
			t.Fatalf("CheckLimits = %v, want none", d)
		}
	})
	for name, l := range map[string]*v1alpha1.LimitsSpec{
		"steps":   av(51, 0, 0),
		"tokens":  av(0, 1001, 0),
		"timeout": av(0, 0, time.Hour+time.Second),
	} {
		t.Run("over the "+name+" ceiling", func(t *testing.T) {
			if d := CheckLimits(eff, l); d == nil {
				t.Fatal("CheckLimits allowed it")
			}
		})
	}
	t.Run("the lowest ceiling names its policy", func(t *testing.T) {
		if d := CheckLimits(eff, av(60, 0, 0)); d == nil || d.Policy != "tight" {
			t.Fatalf("CheckLimits = %v, want denial by tight", d)
		}
	})

	t.Run("unset limits get the ceiling", func(t *testing.T) {
		got := Limits(eff, av(0, 0, 0))
		if got.GetMaxSteps() != 50 || got.GetMaxTokens() != 1000 || got.GetTimeout().AsDuration() != time.Hour {
			t.Fatalf("Limits = %v", got)
		}
	})
	t.Run("set limits stay, and the input is not changed", func(t *testing.T) {
		in := av(10, 500, time.Minute)
		got := Limits(eff, in)
		if got.GetMaxSteps() != 10 || got.GetMaxTokens() != 500 || got.GetTimeout().AsDuration() != time.Minute {
			t.Fatalf("Limits = %v", got)
		}
		got.MaxSteps = 99
		if in.GetMaxSteps() != 10 {
			t.Fatal("Limits changed its input")
		}
	})
	t.Run("never above a ceiling", func(t *testing.T) {
		if got := Limits(eff, av(70, 0, 0)); got.GetMaxSteps() != 50 {
			t.Fatalf("max steps = %d, want 50", got.GetMaxSteps())
		}
	})
	t.Run("no policy changes nothing", func(t *testing.T) {
		spec := &v1alpha1.AgentVersionSpec{Limits: av(0, 0, 0)}
		if got := WithLimits(nil, spec); got.GetLimits().GetMaxSteps() != 0 {
			t.Fatalf("WithLimits = %v", got.GetLimits())
		}
	})
	t.Run("max children is the lowest", func(t *testing.T) {
		if got := MaxChildren(eff); got != 2 {
			t.Fatalf("MaxChildren = %d, want 2", got)
		}
		if got := MaxChildren(nil); got != 0 {
			t.Fatalf("MaxChildren(nil) = %d, want 0", got)
		}
	})
}

func TestResolve(t *testing.T) {
	ctx := context.Background()
	s := store.NewMemoryStore()
	apply := func(kind, colony, name string, spec []byte) {
		t.Helper()
		if _, err := s.Apply(ctx, store.Resource{Kind: kind, Colony: colony, Name: name, Spec: spec}, nil); err != nil {
			t.Fatal(err)
		}
	}
	colonySpec, _ := protojson.Marshal(&v1alpha1.ColonySpec{Policies: []string{"base", "shared"}})
	apply("Colony", "", "acme", colonySpec)
	for _, name := range []string{"base", "shared", "strict"} {
		spec, _ := protojson.Marshal(&v1alpha1.PolicySpec{Limits: &v1alpha1.PolicyLimits{MaxSteps: 5}})
		apply(Kind, "acme", name, spec)
	}
	parent := effective(&v1alpha1.AppliedPolicy{Name: "old", Source: SourceColony, Generation: 3})

	eff, err := Resolve(ctx, s, "acme", &v1alpha1.AgentVersionSpec{Policies: []string{"shared", "strict"}}, parent)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var got []string
	for _, p := range eff.GetPolicies() {
		got = append(got, p.GetSource()+":"+p.GetName())
	}
	want := []string{"colony:base", "colony:shared", "agent-version:strict", "parent:old"}
	if len(got) != len(want) {
		t.Fatalf("policies = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("policies = %v, want %v", got, want)
		}
	}
	if eff.GetPolicies()[0].GetGeneration() != 1 || eff.GetPolicies()[0].GetSpec().GetLimits().GetMaxSteps() != 5 {
		t.Fatalf("snapshot = %v, want generation 1 and its spec", eff.GetPolicies()[0])
	}
	if parent.GetPolicies()[0].GetSource() != SourceColony {
		t.Fatal("Resolve changed the parent's policy")
	}

	if _, err := Resolve(ctx, s, "acme", &v1alpha1.AgentVersionSpec{Policies: []string{"missing"}}, nil); !errors.Is(err, ErrMissing) {
		t.Fatalf("Resolve with a missing Policy: err = %v, want ErrMissing", err)
	}
	known, err := ResolveKnown(ctx, s, "acme", &v1alpha1.AgentVersionSpec{Policies: []string{"missing", "strict"}})
	if err != nil || len(known.GetPolicies()) != 3 {
		t.Fatalf("ResolveKnown = %v, %v; want base, shared and strict", known, err)
	}
}

func TestNeedsApproval(t *testing.T) {
	rule := func(tool, risk string, timeout time.Duration, serverTools ...string) *v1alpha1.ApprovalRule {
		r := &v1alpha1.ApprovalRule{Tool: tool, RiskClass: risk, ServerTools: serverTools}
		if timeout > 0 {
			r.Timeout = durationpb.New(timeout)
		}
		return r
	}
	gated := func(rules ...*v1alpha1.ApprovalRule) *v1alpha1.PolicySpec {
		return &v1alpha1.PolicySpec{Approvals: rules}
	}
	pay := Tool{Name: "bank", ServerTool: "pay", RiskClass: RiskExternalMoney}
	balance := Tool{Name: "bank", ServerTool: "balance", RiskClass: RiskRead}
	unclassified := Tool{Name: "mystery"}
	tests := []struct {
		name        string
		eff         *v1alpha1.EffectivePolicy
		tool        Tool
		wantPolicy  string
		wantTimeout time.Duration
	}{
		{"no policy", nil, pay, "", 0},
		{"no approval rules", effective(applied("p", toolRules(nil, nil))), pay, "", 0},
		{"by risk class, default timeout", effective(applied("p", gated(rule("", RiskExternalMoney, 0)))), pay, "p", DefaultApprovalTimeout},
		{"another risk class", effective(applied("p", gated(rule("", RiskExternalMoney, 0)))), balance, "", 0},
		{"by tool and server tool", effective(applied("p", gated(rule("bank", "", 0, "pay")))), pay, "p", time.Hour},
		{"a server tool not named", effective(applied("p", gated(rule("bank", "", 0, "pay")))), balance, "", 0},
		{"a whole tool", effective(applied("p", gated(rule("bank", "", 10*time.Minute)))), balance, "p", 10 * time.Minute},
		{"unclassified is destructive", effective(applied("p", gated(rule("", RiskDestructive, 0)))), unclassified, "p", time.Hour},
		{
			"the shortest timeout of every match wins",
			effective(
				applied("slow", gated(rule("bank", "", 2*time.Hour))),
				applied("quick", gated(rule("", RiskExternalMoney, 5*time.Minute), rule("bank", "", 30*time.Minute))),
			),
			pay, "quick", 5 * time.Minute,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NeedsApproval(tc.eff, tc.tool)
			if tc.wantPolicy == "" {
				if g != nil {
					t.Fatalf("gate = %+v, want none", g)
				}
				return
			}
			if g == nil || g.Policy != tc.wantPolicy || g.Timeout != tc.wantTimeout {
				t.Fatalf("gate = %+v, want %s for %s", g, tc.wantPolicy, tc.wantTimeout)
			}
		})
	}
}
