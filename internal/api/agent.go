package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// AgentHandler implements hivedv1alpha1connect.AgentServiceHandler. It
// never writes an AgentVersion spec — only AgentVersionHandler does that —
// and Agent.status.current is set via ApplyStatus, not by anything here;
// there is no controller in M0 to set it automatically.
type AgentHandler struct {
	store store.ResourceStore
}

func NewAgentHandler(s store.ResourceStore) *AgentHandler {
	return &AgentHandler{store: s}
}

func agentToResource(a *v1alpha1.Agent) (store.Resource, error) {
	r, err := resourceFromMeta("Agent", a.GetMetadata())
	if err != nil {
		return store.Resource{}, err
	}
	spec, err := marshalSpec(a.GetSpec())
	if err != nil {
		return store.Resource{}, err
	}
	r.Spec = spec
	return r, nil
}

func resourceToAgent(r store.Resource) (*v1alpha1.Agent, error) {
	spec := &v1alpha1.AgentSpec{}
	if err := unmarshalSpec(r.Spec, spec); err != nil {
		return nil, err
	}
	status := &v1alpha1.AgentStatus{}
	if err := unmarshalSpec(r.Status, status); err != nil {
		return nil, err
	}
	return &v1alpha1.Agent{Metadata: toObjectMeta(r), Spec: spec, Status: status}, nil
}

func (h *AgentHandler) Apply(ctx context.Context, req *connect.Request[v1alpha1.ApplyAgentRequest]) (*connect.Response[v1alpha1.Agent], error) {
	obj := req.Msg.GetObject()
	if obj == nil {
		return nil, invalidArgument("api: object is required")
	}
	r, err := agentToResource(obj)
	if err != nil {
		return nil, err
	}
	if err := scopeColonyResource(ctx, h.store, &r); err != nil {
		return nil, err
	}
	ifVersion, err := h.checkBinding(ctx, r, obj.GetSpec().GetOnBehalfOf(), req.Msg.IfResourceVersion)
	if err != nil {
		return nil, err
	}
	saved, err := h.store.Apply(ctx, r, ifVersion)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToAgent(saved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

// checkBinding validates spec.on_behalf_of and refuses to set or change it for
// a caller that may not. A binding decides on whose behalf the Agent's Runs
// act, which StewarD and others act on, so only a hive-wide operator may
// choose one, or a signed-in person may bind an Agent to themselves. A
// Colony operator may re-apply an Agent with its binding unchanged. The
// write is then made conditional on the version checked, so a binding cannot
// change between the check and the write.
func (h *AgentHandler) checkBinding(ctx context.Context, r store.Resource, want *v1alpha1.Person, ifVersion *int64) (*int64, error) {
	next := runs.PersonFrom(want)
	if err := next.Validate(); err != nil {
		return nil, invalidArgument("api: spec.on_behalf_of: " + strings.TrimPrefix(err.Error(), "identity: "))
	}
	p, _ := identity.PrincipalFromContext(ctx)
	if p.Kind == identity.KindInsecureDev || (p.Kind == identity.KindOperator && p.Colony == "") {
		return ifVersion, nil
	}
	var version int64 // 0: the Agent must not exist yet
	var current identity.Person
	switch stored, err := h.store.Get(ctx, "Agent", r.Colony, r.Name); {
	case err == nil:
		version = stored.ResourceVersion
		a, err := resourceToAgent(stored)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		current = runs.PersonFrom(a.GetSpec().GetOnBehalfOf())
	case !errors.Is(err, store.ErrNotFound):
		return nil, mapStoreErr(err)
	}
	// Removing a binding only narrows, so any operator of the Colony may.
	if next != current && !next.IsZero() && next != p.Person {
		return nil, permissionDenied("api: only a hive-wide operator may bind an Agent to a person (spec.on_behalf_of), " +
			"or a signed-in person to themselves")
	}
	if ifVersion != nil && *ifVersion != version {
		return nil, mapStoreErr(fmt.Errorf("%w: Agent/%s/%s", store.ErrConflict, r.Colony, r.Name))
	}
	return &version, nil
}

func (h *AgentHandler) Get(ctx context.Context, req *connect.Request[v1alpha1.GetAgentRequest]) (*connect.Response[v1alpha1.Agent], error) {
	colony, err := scopeColony(ctx, req.Msg.Colony)
	if err != nil {
		return nil, err
	}
	r, err := h.store.Get(ctx, "Agent", colony, req.Msg.Name)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToAgent(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *AgentHandler) List(ctx context.Context, req *connect.Request[v1alpha1.ListAgentsRequest]) (*connect.Response[v1alpha1.ListAgentsResponse], error) {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return nil, err
	}
	res, err := h.store.List(ctx, "Agent", opts)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	items := make([]*v1alpha1.Agent, 0, len(res.Items))
	for _, r := range res.Items {
		a, err := resourceToAgent(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		items = append(items, a)
	}
	return connect.NewResponse(&v1alpha1.ListAgentsResponse{Items: items, ListMeta: toListMeta(res)}), nil
}

func (h *AgentHandler) Watch(ctx context.Context, req *connect.Request[v1alpha1.WatchAgentsRequest], stream *connect.ServerStream[v1alpha1.AgentWatchEvent]) error {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return err
	}
	ch, err := h.store.Watch(ctx, "Agent", opts, req.Msg.SinceResourceVersion)
	if err != nil {
		return mapStoreErr(err)
	}
	return watchLoop(ctx, ch, func(ev store.WatchEvent) (*v1alpha1.AgentWatchEvent, error) {
		out := &v1alpha1.AgentWatchEvent{Type: toWatchEventType(ev.Type), ResourceVersion: ev.ResourceVersion}
		if ev.Type != store.WatchBookmark {
			a, err := resourceToAgent(ev.Object)
			if err != nil {
				return nil, err
			}
			out.Object = a
		}
		return out, nil
	}, stream.Send)
}

// AgentVersionHandler implements hivedv1alpha1connect.AgentVersionServiceHandler.
// Apply is create-or-identical-noop only — internal/store enforces that an
// update whose spec differs from an existing (colony, name) is rejected as
// immutable (store.ErrImmutable -> CodeFailedPrecondition).
type AgentVersionHandler struct {
	store store.ResourceStore
}

func NewAgentVersionHandler(s store.ResourceStore) *AgentVersionHandler {
	return &AgentVersionHandler{store: s}
}

func agentVersionToResource(av *v1alpha1.AgentVersion) (store.Resource, error) {
	r, err := resourceFromMeta("AgentVersion", av.GetMetadata())
	if err != nil {
		return store.Resource{}, err
	}
	if av.GetSpec().GetAgent() == "" {
		return store.Resource{}, invalidArgument("api: spec.agent is required")
	}
	// Refused rather than stored and silently not enforced.
	if av.GetSpec().GetLimits().GetMaxCost() != "" {
		return store.Resource{}, invalidArgument("api: spec.limits.max_cost is not supported: there is no price table to enforce it with; use max_tokens")
	}
	if av.GetSpec().GetLimits().GetMaxTokens() < 0 {
		return store.Resource{}, invalidArgument("api: spec.limits.max_tokens must not be negative")
	}
	if err := validatePolicyNames(av.GetSpec().GetPolicies()); err != nil {
		return store.Resource{}, err
	}
	if err := validateEgressHosts("spec.runtime.egress", av.GetSpec().GetRuntime().GetEgress()); err != nil {
		return store.Resource{}, err
	}
	spec, err := marshalSpec(av.GetSpec())
	if err != nil {
		return store.Resource{}, err
	}
	r.Spec = spec
	return r, nil
}

func resourceToAgentVersion(r store.Resource) (*v1alpha1.AgentVersion, error) {
	spec := &v1alpha1.AgentVersionSpec{}
	if err := unmarshalSpec(r.Spec, spec); err != nil {
		return nil, err
	}
	status := &v1alpha1.AgentVersionStatus{}
	if err := unmarshalSpec(r.Status, status); err != nil {
		return nil, err
	}
	return &v1alpha1.AgentVersion{Metadata: toObjectMeta(r), Spec: spec, Status: status}, nil
}

func (h *AgentVersionHandler) Apply(ctx context.Context, req *connect.Request[v1alpha1.ApplyAgentVersionRequest]) (*connect.Response[v1alpha1.AgentVersion], error) {
	obj := req.Msg.GetObject()
	if obj == nil {
		return nil, invalidArgument("api: object is required")
	}
	r, err := agentVersionToResource(obj)
	if err != nil {
		return nil, err
	}
	if err := scopeColonyResource(ctx, h.store, &r); err != nil {
		return nil, err
	}
	if err := requireExists(ctx, h.store, "Agent", r.Colony, obj.GetSpec().GetAgent(), "spec.agent"); err != nil {
		return nil, err
	}
	// Re-applying the spec that is stored changes nothing, so it succeeds
	// whatever Policies say now: they are checked when a Run is scheduled.
	unchanged, err := h.unchanged(ctx, r.Colony, r.Name, obj.GetSpec())
	if err != nil {
		return nil, err
	}
	if !unchanged {
		if err := h.checkPolicies(ctx, r.Colony, obj.GetSpec()); err != nil {
			return nil, err
		}
	}
	saved, err := h.store.Apply(ctx, r, req.Msg.IfResourceVersion)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToAgentVersion(saved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

// unchanged reports whether the AgentVersion is stored with this spec.
func (h *AgentVersionHandler) unchanged(ctx context.Context, colony, name string, spec *v1alpha1.AgentVersionSpec) (bool, error) {
	res, err := h.store.Get(ctx, "AgentVersion", colony, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, mapStoreErr(err)
	}
	stored, err := resourceToAgentVersion(res)
	if err != nil {
		return false, connect.NewError(connect.CodeInternal, err)
	}
	return proto.Equal(stored.GetSpec(), spec), nil
}

// checkPolicies refuses a new AgentVersion that names a missing Policy, or
// that could never run under the Policies known now.
func (h *AgentVersionHandler) checkPolicies(ctx context.Context, colony string, spec *v1alpha1.AgentVersionSpec) error {
	// An AgentVersion cannot be changed later, so a Policy it names must
	// exist now (ADR-0009). A Colony may name one that does not exist yet.
	for _, name := range spec.GetPolicies() {
		if err := requireExists(ctx, h.store, "Policy", colony, name, "spec.policies"); err != nil {
			return err
		}
	}
	// The check when a Run is scheduled is the one that counts.
	eff, err := policy.ResolveKnown(ctx, h.store, colony, spec)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if m := spec.GetModel(); m.GetProvider() != "" || m.GetName() != "" {
		if d := policy.CheckModel(eff, m.GetProvider(), m.GetName()); d != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("api: spec.model: %w", d))
		}
	}
	if d := policy.CheckLimits(eff, spec.GetLimits()); d != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("api: spec.limits: %w", d))
	}
	// Only a Policy that refuses a host is an error here. That no Policy
	// allows it yet is not: one may be added to the Colony before a Run.
	if _, d := policy.CheckEgressAll(eff, spec.GetRuntime().GetEgress()); d != nil && d.Policy != "" {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("api: spec.runtime.egress: %w", d))
	}
	return nil
}

func (h *AgentVersionHandler) Get(ctx context.Context, req *connect.Request[v1alpha1.GetAgentVersionRequest]) (*connect.Response[v1alpha1.AgentVersion], error) {
	colony, err := scopeColony(ctx, req.Msg.Colony)
	if err != nil {
		return nil, err
	}
	r, err := h.store.Get(ctx, "AgentVersion", colony, req.Msg.Name)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToAgentVersion(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *AgentVersionHandler) List(ctx context.Context, req *connect.Request[v1alpha1.ListAgentVersionsRequest]) (*connect.Response[v1alpha1.ListAgentVersionsResponse], error) {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return nil, err
	}
	res, err := h.store.List(ctx, "AgentVersion", opts)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	items := make([]*v1alpha1.AgentVersion, 0, len(res.Items))
	for _, r := range res.Items {
		av, err := resourceToAgentVersion(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		items = append(items, av)
	}
	return connect.NewResponse(&v1alpha1.ListAgentVersionsResponse{Items: items, ListMeta: toListMeta(res)}), nil
}

func (h *AgentVersionHandler) Watch(ctx context.Context, req *connect.Request[v1alpha1.WatchAgentVersionsRequest], stream *connect.ServerStream[v1alpha1.AgentVersionWatchEvent]) error {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return err
	}
	ch, err := h.store.Watch(ctx, "AgentVersion", opts, req.Msg.SinceResourceVersion)
	if err != nil {
		return mapStoreErr(err)
	}
	return watchLoop(ctx, ch, func(ev store.WatchEvent) (*v1alpha1.AgentVersionWatchEvent, error) {
		out := &v1alpha1.AgentVersionWatchEvent{Type: toWatchEventType(ev.Type), ResourceVersion: ev.ResourceVersion}
		if ev.Type != store.WatchBookmark {
			av, err := resourceToAgentVersion(ev.Object)
			if err != nil {
				return nil, err
			}
			out.Object = av
		}
		return out, nil
	}, stream.Send)
}
