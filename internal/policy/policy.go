// Package policy resolves and evaluates Policies (ADR-0009). It is used only
// by the Keeper: the Scheduler resolves a Run's effective policy once, and the
// Tool Broker, the Model Gateway and the Drone service read the copy stored
// with the Run. Nothing here runs in a Cell.
//
// Policies only restrict. A tool or model is allowed when no Policy denies it
// and every Policy with an allow list matches it, and each limit is the lowest
// any Policy sets.
package policy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

// Kind is the store kind of a Policy.
const Kind = "Policy"

// Sources of an AppliedPolicy.
const (
	SourceColony       = "colony"
	SourceAgentVersion = "agent-version"
	SourceParent       = "parent"
)

// Risk classes (ADR-0009). The set is closed.
const (
	RiskRead          = "read"
	RiskWrite         = "write"
	RiskDestructive   = "destructive"
	RiskExternalMoney = "external-money"
)

// ValidRiskClass reports whether c is one of the four risk classes.
func ValidRiskClass(c string) bool {
	switch c {
	case RiskRead, RiskWrite, RiskDestructive, RiskExternalMoney:
		return true
	}
	return false
}

// riskOf is the class a rule sees for a Tool: one without a valid class is
// treated as destructive, so forgetting to classify a Tool never makes it
// less guarded.
func riskOf(c string) string {
	if ValidRiskClass(c) {
		return c
	}
	return RiskDestructive
}

// ErrMissing means a Policy that a Colony or AgentVersion names does not
// exist. A missing Policy never means "no rules".
var ErrMissing = errors.New("policy: a named Policy does not exist")

// Resolve builds the effective policy of a Run: the Policies its Colony and
// its AgentVersion name, as they are now, plus the parent's effective policy
// for a child Run.
func Resolve(ctx context.Context, rs store.ResourceStore, colony string, av *v1alpha1.AgentVersionSpec, parent *v1alpha1.EffectivePolicy) (*v1alpha1.EffectivePolicy, error) {
	colonyPolicies, err := colonyPolicyNames(ctx, rs, colony)
	if err != nil {
		return nil, err
	}
	out := &v1alpha1.EffectivePolicy{}
	seen := map[string]bool{}
	for _, list := range []struct {
		source string
		names  []string
	}{
		{SourceColony, colonyPolicies},
		{SourceAgentVersion, av.GetPolicies()},
	} {
		for _, name := range list.names {
			if seen[name] {
				continue
			}
			seen[name] = true
			applied, err := load(ctx, rs, colony, name)
			if err != nil {
				return nil, err
			}
			applied.Source = list.source
			out.Policies = append(out.Policies, applied)
		}
	}
	for _, p := range parent.GetPolicies() {
		inherited := proto.Clone(p).(*v1alpha1.AppliedPolicy)
		inherited.Source = SourceParent
		out.Policies = append(out.Policies, inherited)
	}
	return out, nil
}

// ResolveKnown is Resolve for a check made at apply time, which is a
// convenience: Policies that do not exist yet are left out instead of
// failing, since the check at scheduling is the one that counts.
func ResolveKnown(ctx context.Context, rs store.ResourceStore, colony string, av *v1alpha1.AgentVersionSpec) (*v1alpha1.EffectivePolicy, error) {
	colonyPolicies, err := colonyPolicyNames(ctx, rs, colony)
	if err != nil {
		return nil, err
	}
	out := &v1alpha1.EffectivePolicy{}
	seen := map[string]bool{}
	for _, name := range slices.Concat(colonyPolicies, av.GetPolicies()) {
		if seen[name] {
			continue
		}
		seen[name] = true
		applied, err := load(ctx, rs, colony, name)
		if errors.Is(err, ErrMissing) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out.Policies = append(out.Policies, applied)
	}
	return out, nil
}

func colonyPolicyNames(ctx context.Context, rs store.ResourceStore, colony string) ([]string, error) {
	res, err := rs.Get(ctx, "Colony", "", colony)
	if err != nil {
		return nil, fmt.Errorf("policy: get Colony %q: %w", colony, err)
	}
	spec := &v1alpha1.ColonySpec{}
	if len(res.Spec) > 0 {
		if err := protojson.Unmarshal(res.Spec, spec); err != nil {
			return nil, fmt.Errorf("policy: decode Colony %q: %w", colony, err)
		}
	}
	return spec.GetPolicies(), nil
}

func load(ctx context.Context, rs store.ResourceStore, colony, name string) (*v1alpha1.AppliedPolicy, error) {
	res, err := rs.Get(ctx, Kind, colony, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: Policy %q in colony %q", ErrMissing, name, colony)
	}
	if err != nil {
		return nil, fmt.Errorf("policy: get Policy %q: %w", name, err)
	}
	spec := &v1alpha1.PolicySpec{}
	if len(res.Spec) > 0 {
		if err := protojson.Unmarshal(res.Spec, spec); err != nil {
			return nil, fmt.Errorf("policy: decode Policy %q: %w", name, err)
		}
	}
	return &v1alpha1.AppliedPolicy{Name: name, Generation: res.Generation, Spec: spec}, nil
}

// Denial says which Policy refused something and why. A nil Denial allows.
// Policy is empty when no single Policy refused, as when egress is asked for
// and no Policy allows it.
type Denial struct {
	Policy string
	Reason string
}

func (d *Denial) Error() string {
	if d.Policy == "" {
		return d.Reason
	}
	return fmt.Sprintf("Policy %q: %s", d.Policy, d.Reason)
}

// Tool is a tool as a Policy sees it.
type Tool struct {
	// Name is the Tool resource.
	Name string
	// ServerTool is the tool's name on an MCP server, empty for a Tool the
	// Keeper serves itself.
	ServerTool string
	// RiskClass is the Tool's spec.risk_class as stored.
	RiskClass string
}

// ModelName is the name the model calls the tool by, as the Tool Broker
// offers it and as ToolCalled and PolicyDenied Events name it: <tool>__<server
// tool> for a tool of an MCP server.
func (t Tool) ModelName() string {
	if t.ServerTool != "" {
		return t.Name + "__" + t.ServerTool
	}
	return t.Name
}

func (t Tool) String() string {
	if t.ServerTool != "" {
		return t.Name + "/" + t.ServerTool
	}
	return t.Name
}

func matchTool(tool, riskClass string, serverTools []string, t Tool) bool {
	if riskClass != "" {
		return riskClass == riskOf(t.RiskClass)
	}
	if tool != t.Name {
		return false
	}
	return len(serverTools) == 0 || slices.Contains(serverTools, t.ServerTool)
}

func matchesAny(ms []*v1alpha1.ToolMatcher, t Tool) bool {
	return slices.ContainsFunc(ms, func(m *v1alpha1.ToolMatcher) bool {
		return matchTool(m.GetTool(), m.GetRiskClass(), m.GetServerTools(), t)
	})
}

// CheckTool decides whether the Run may be offered and may call t.
func CheckTool(eff *v1alpha1.EffectivePolicy, t Tool) *Denial {
	for _, p := range eff.GetPolicies() {
		rules := p.GetSpec().GetTools()
		if matchesAny(rules.GetDeny(), t) {
			return &Denial{Policy: p.GetName(), Reason: fmt.Sprintf("denies the tool %s", t)}
		}
		if len(rules.GetAllow()) > 0 && !matchesAny(rules.GetAllow(), t) {
			return &Denial{Policy: p.GetName(), Reason: fmt.Sprintf("does not allow the tool %s", t)}
		}
	}
	return nil
}

// DefaultApprovalTimeout is how long an Approval waits when its rule sets no
// timeout.
const DefaultApprovalTimeout = time.Hour

// Gate says that a call waits for an Approval: which Policy holds it, and for
// how long at most. A nil Gate lets the call go ahead.
type Gate struct {
	Policy  string
	Timeout time.Duration
}

// NeedsApproval decides whether a call of t waits for a person. It does when
// any approval rule of any Policy matches t; the shortest matching timeout
// applies, and the Policy that set it is named.
func NeedsApproval(eff *v1alpha1.EffectivePolicy, t Tool) *Gate {
	var g *Gate
	for _, p := range eff.GetPolicies() {
		for _, rule := range p.GetSpec().GetApprovals() {
			if !matchTool(rule.GetTool(), rule.GetRiskClass(), rule.GetServerTools(), t) {
				continue
			}
			timeout := DefaultApprovalTimeout
			if d := rule.GetTimeout().AsDuration(); rule.GetTimeout() != nil && d > 0 {
				timeout = d
			}
			if g == nil || timeout < g.Timeout {
				g = &Gate{Policy: p.GetName(), Timeout: timeout}
			}
		}
	}
	return g
}

// RiskOf is the risk class a Policy sees for a Tool's stored risk class:
// destructive when it is missing or not one of the four.
func RiskOf(c string) string { return riskOf(c) }

func matchesModel(ms []*v1alpha1.ModelMatcher, provider, name string) bool {
	return slices.ContainsFunc(ms, func(m *v1alpha1.ModelMatcher) bool {
		return m.GetProvider() == provider && (m.GetName() == "" || m.GetName() == name)
	})
}

// CheckModel decides whether the Run may use the model provider/name.
func CheckModel(eff *v1alpha1.EffectivePolicy, provider, name string) *Denial {
	for _, p := range eff.GetPolicies() {
		rules := p.GetSpec().GetModels()
		if matchesModel(rules.GetDeny(), provider, name) {
			return &Denial{Policy: p.GetName(), Reason: fmt.Sprintf("denies the model %s/%s", provider, name)}
		}
		if len(rules.GetAllow()) > 0 && !matchesModel(rules.GetAllow(), provider, name) {
			return &Denial{Policy: p.GetName(), Reason: fmt.Sprintf("does not allow the model %s/%s", provider, name)}
		}
	}
	return nil
}

// ceiling is the lowest positive value among the Policies, with the one that
// set it.
type ceiling[T int64 | int32 | time.Duration] struct {
	value  T
	policy string
}

func lowest[T int64 | int32 | time.Duration](eff *v1alpha1.EffectivePolicy, get func(*v1alpha1.PolicyLimits) T) ceiling[T] {
	var c ceiling[T]
	for _, p := range eff.GetPolicies() {
		if v := get(p.GetSpec().GetLimits()); v > 0 && (c.value == 0 || v < c.value) {
			c = ceiling[T]{v, p.GetName()}
		}
	}
	return c
}

func timeoutOf(l *v1alpha1.PolicyLimits) time.Duration {
	if l.GetTimeout() == nil {
		return 0
	}
	return l.GetTimeout().AsDuration()
}

// CheckLimits refuses AgentVersion limits over a Policy's ceiling.
func CheckLimits(eff *v1alpha1.EffectivePolicy, l *v1alpha1.LimitsSpec) *Denial {
	if c := lowest(eff, (*v1alpha1.PolicyLimits).GetMaxSteps); c.value > 0 && l.GetMaxSteps() > c.value {
		return &Denial{Policy: c.policy, Reason: fmt.Sprintf("limits.max_steps %d is over its ceiling of %d", l.GetMaxSteps(), c.value)}
	}
	if c := lowest(eff, (*v1alpha1.PolicyLimits).GetMaxTokens); c.value > 0 && l.GetMaxTokens() > c.value {
		return &Denial{Policy: c.policy, Reason: fmt.Sprintf("limits.max_tokens %d is over its ceiling of %d", l.GetMaxTokens(), c.value)}
	}
	if c := lowest(eff, timeoutOf); c.value > 0 && l.GetTimeout().AsDuration() > c.value {
		return &Denial{Policy: c.policy, Reason: fmt.Sprintf("limits.timeout %s is over its ceiling of %s", l.GetTimeout().AsDuration(), c.value)}
	}
	return nil
}

// Limits returns the limits a Run runs with: the AgentVersion's, with each one
// it leaves unset taken from the Policies' ceiling, and none above a ceiling.
// av is not changed.
func Limits(eff *v1alpha1.EffectivePolicy, av *v1alpha1.LimitsSpec) *v1alpha1.LimitsSpec {
	out := &v1alpha1.LimitsSpec{}
	if av != nil {
		out = proto.Clone(av).(*v1alpha1.LimitsSpec)
	}
	if c := lowest(eff, (*v1alpha1.PolicyLimits).GetMaxSteps); c.value > 0 && (out.GetMaxSteps() <= 0 || out.GetMaxSteps() > c.value) {
		out.MaxSteps = c.value
	}
	if c := lowest(eff, (*v1alpha1.PolicyLimits).GetMaxTokens); c.value > 0 && (out.GetMaxTokens() <= 0 || out.GetMaxTokens() > c.value) {
		out.MaxTokens = c.value
	}
	if c := lowest(eff, timeoutOf); c.value > 0 {
		if d := out.GetTimeout().AsDuration(); out.GetTimeout() == nil || d <= 0 || d > c.value {
			out.Timeout = durationpb.New(c.value)
		}
	}
	return out
}

// WithLimits returns a copy of av that carries the Run's effective limits.
func WithLimits(eff *v1alpha1.EffectivePolicy, av *v1alpha1.AgentVersionSpec) *v1alpha1.AgentVersionSpec {
	out := proto.Clone(av).(*v1alpha1.AgentVersionSpec)
	if len(eff.GetPolicies()) > 0 {
		out.Limits = Limits(eff, av.GetLimits())
	}
	return out
}

// MaxChildren is the lowest max_children any Policy sets, or 0 for none.
func MaxChildren(eff *v1alpha1.EffectivePolicy) int {
	return int(lowest(eff, (*v1alpha1.PolicyLimits).GetMaxChildren).value)
}
