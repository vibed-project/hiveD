package api

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/store"
)

// PolicyHandler implements hivedv1alpha1connect.PolicyServiceHandler. Policy
// is a mutable, colony-scoped kind (ADR-0009). Apply checks that the rules are
// well formed; nothing here evaluates them against a Run.
type PolicyHandler struct {
	store store.ResourceStore
}

func NewPolicyHandler(s store.ResourceStore) *PolicyHandler {
	return &PolicyHandler{store: s}
}

// maxApprovalTimeout bounds how long a held tool call may wait. An approval
// rule without a timeout waits one hour (ADR-0009).
const maxApprovalTimeout = 24 * time.Hour

func policyToResource(p *v1alpha1.Policy) (store.Resource, error) {
	r, err := resourceFromMeta("Policy", p.GetMetadata())
	if err != nil {
		return store.Resource{}, err
	}
	if err := validatePolicySpec(p.GetSpec()); err != nil {
		return store.Resource{}, err
	}
	spec, err := marshalSpec(p.GetSpec())
	if err != nil {
		return store.Resource{}, err
	}
	r.Spec = spec
	return r, nil
}

// validatePolicySpec refuses a rule that is malformed or that could be read
// two ways, so that a Policy never means something other than it says.
func validatePolicySpec(spec *v1alpha1.PolicySpec) error {
	for _, list := range []struct {
		field    string
		matchers []*v1alpha1.ToolMatcher
	}{
		{"spec.tools.allow", spec.GetTools().GetAllow()},
		{"spec.tools.deny", spec.GetTools().GetDeny()},
	} {
		for i, m := range list.matchers {
			if err := validateToolMatcher(fmt.Sprintf("%s[%d]", list.field, i), m.GetTool(), m.GetServerTools(), m.GetRiskClass()); err != nil {
				return err
			}
		}
	}
	for _, list := range []struct {
		field    string
		matchers []*v1alpha1.ModelMatcher
	}{
		{"spec.models.allow", spec.GetModels().GetAllow()},
		{"spec.models.deny", spec.GetModels().GetDeny()},
	} {
		for i, m := range list.matchers {
			if m.GetProvider() == "" {
				return invalidArgument(fmt.Sprintf("api: %s[%d].provider is required", list.field, i))
			}
		}
	}
	for i, a := range spec.GetApprovals() {
		field := fmt.Sprintf("spec.approvals[%d]", i)
		if err := validateToolMatcher(field, a.GetTool(), a.GetServerTools(), a.GetRiskClass()); err != nil {
			return err
		}
		if a.Timeout != nil {
			if err := validateDuration(field+".timeout", a.GetTimeout()); err != nil {
				return err
			}
			if a.GetTimeout().AsDuration() > maxApprovalTimeout {
				return invalidArgument(fmt.Sprintf("api: %s.timeout must be at most %s", field, maxApprovalTimeout))
			}
		}
	}
	if err := validateEgressHosts("spec.egress.allow", spec.GetEgress().GetAllow()); err != nil {
		return err
	}
	if err := validateEgressHosts("spec.egress.deny", spec.GetEgress().GetDeny()); err != nil {
		return err
	}
	limits := spec.GetLimits()
	if limits.GetMaxSteps() < 0 {
		return invalidArgument("api: spec.limits.max_steps must not be negative")
	}
	if limits.GetMaxTokens() < 0 {
		return invalidArgument("api: spec.limits.max_tokens must not be negative")
	}
	if limits.GetMaxChildren() < 0 {
		return invalidArgument("api: spec.limits.max_children must not be negative")
	}
	if limits.GetTimeout() != nil {
		if err := validateDuration("spec.limits.timeout", limits.GetTimeout()); err != nil {
			return err
		}
	}
	return nil
}

// validateEgressHosts checks a list of egress hosts (ADR-0009): at most
// policy.MaxEgressHosts, each a host name or a *.domain wildcard, no repeats.
func validateEgressHosts(field string, hosts []string) error {
	if len(hosts) > policy.MaxEgressHosts {
		return invalidArgument(fmt.Sprintf("api: %s has %d hosts, at most %d are allowed", field, len(hosts), policy.MaxEgressHosts))
	}
	seen := map[string]bool{}
	for i, h := range hosts {
		if err := policy.ValidEgressHost(h); err != nil {
			return invalidArgument(fmt.Sprintf("api: %s[%d]: %v", field, i, err))
		}
		if seen[h] {
			return invalidArgument(fmt.Sprintf("api: %s[%d]: %q is listed twice", field, i, h))
		}
		seen[h] = true
	}
	return nil
}

// validateToolMatcher checks one tool matcher: exactly one of tool and
// riskClass, serverTools only with tool, and a risk class from the closed set.
func validateToolMatcher(field, tool string, serverTools []string, riskClass string) error {
	switch {
	case tool == "" && riskClass == "":
		return invalidArgument(fmt.Sprintf("api: %s must set tool or risk_class", field))
	case tool != "" && riskClass != "":
		return invalidArgument(fmt.Sprintf("api: %s sets both tool and risk_class; use two matchers", field))
	case riskClass != "":
		if !policy.ValidRiskClass(riskClass) {
			return invalidArgument(fmt.Sprintf("api: %s.risk_class %q is invalid: want read, write, destructive or external-money", field, riskClass))
		}
		if len(serverTools) > 0 {
			return invalidArgument(fmt.Sprintf("api: %s.server_tools needs tool, not risk_class", field))
		}
	default:
		if err := validateName(field+".tool", tool); err != nil {
			return err
		}
		for j, st := range serverTools {
			if st == "" {
				return invalidArgument(fmt.Sprintf("api: %s.server_tools[%d] is empty", field, j))
			}
		}
	}
	return nil
}

// validateDuration requires a well-formed, positive duration.
func validateDuration(field string, d *durationpb.Duration) error {
	if err := d.CheckValid(); err != nil {
		return invalidArgument(fmt.Sprintf("api: %s is invalid: %v", field, err))
	}
	if d.AsDuration() <= 0 {
		return invalidArgument(fmt.Sprintf("api: %s must be positive", field))
	}
	return nil
}

// validatePolicyNames checks the shape of the Policy names a Colony or an
// AgentVersion lists.
func validatePolicyNames(names []string) error {
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		if err := validateName(fmt.Sprintf("spec.policies[%d]", i), name); err != nil {
			return err
		}
		if seen[name] {
			return invalidArgument(fmt.Sprintf("api: spec.policies lists %q twice", name))
		}
		seen[name] = true
	}
	return nil
}

func resourceToPolicy(r store.Resource) (*v1alpha1.Policy, error) {
	spec := &v1alpha1.PolicySpec{}
	if err := unmarshalSpec(r.Spec, spec); err != nil {
		return nil, err
	}
	status := &v1alpha1.PolicyStatus{}
	if err := unmarshalSpec(r.Status, status); err != nil {
		return nil, err
	}
	return &v1alpha1.Policy{Metadata: toObjectMeta(r), Spec: spec, Status: status}, nil
}

func (h *PolicyHandler) Apply(ctx context.Context, req *connect.Request[v1alpha1.ApplyPolicyRequest]) (*connect.Response[v1alpha1.Policy], error) {
	obj := req.Msg.GetObject()
	if obj == nil {
		return nil, invalidArgument("api: object is required")
	}
	r, err := policyToResource(obj)
	if err != nil {
		return nil, err
	}
	if err := scopeColonyResource(ctx, h.store, &r); err != nil {
		return nil, err
	}
	saved, err := h.store.Apply(ctx, r, req.Msg.IfResourceVersion)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToPolicy(saved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *PolicyHandler) Get(ctx context.Context, req *connect.Request[v1alpha1.GetPolicyRequest]) (*connect.Response[v1alpha1.Policy], error) {
	colony, err := scopeColony(ctx, req.Msg.Colony)
	if err != nil {
		return nil, err
	}
	r, err := h.store.Get(ctx, "Policy", colony, req.Msg.Name)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToPolicy(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *PolicyHandler) List(ctx context.Context, req *connect.Request[v1alpha1.ListPoliciesRequest]) (*connect.Response[v1alpha1.ListPoliciesResponse], error) {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return nil, err
	}
	res, err := h.store.List(ctx, "Policy", opts)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	items := make([]*v1alpha1.Policy, 0, len(res.Items))
	for _, r := range res.Items {
		p, err := resourceToPolicy(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		items = append(items, p)
	}
	return connect.NewResponse(&v1alpha1.ListPoliciesResponse{Items: items, ListMeta: toListMeta(res)}), nil
}

func (h *PolicyHandler) Watch(ctx context.Context, req *connect.Request[v1alpha1.WatchPoliciesRequest], stream *connect.ServerStream[v1alpha1.PolicyWatchEvent]) error {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return err
	}
	ch, err := h.store.Watch(ctx, "Policy", opts, req.Msg.SinceResourceVersion)
	if err != nil {
		return mapStoreErr(err)
	}
	return watchLoop(ctx, ch, func(ev store.WatchEvent) (*v1alpha1.PolicyWatchEvent, error) {
		out := &v1alpha1.PolicyWatchEvent{Type: toWatchEventType(ev.Type), ResourceVersion: ev.ResourceVersion}
		if ev.Type != store.WatchBookmark {
			p, err := resourceToPolicy(ev.Object)
			if err != nil {
				return nil, err
			}
			out.Object = p
		}
		return out, nil
	}, stream.Send)
}
