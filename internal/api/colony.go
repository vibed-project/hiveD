package api

import (
	"context"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

// ColonyHandler implements hivedv1alpha1connect.ColonyServiceHandler.
// Colony is hive-scoped: it is its own tenant boundary, so it is stored
// with an empty store.Resource.Colony field (the resource IS the colony).
type ColonyHandler struct {
	store store.ResourceStore
}

func NewColonyHandler(s store.ResourceStore) *ColonyHandler {
	return &ColonyHandler{store: s}
}

func colonyToResource(c *v1alpha1.Colony) (store.Resource, error) {
	r, err := resourceFromMeta("Colony", c.GetMetadata())
	if err != nil {
		return store.Resource{}, err
	}
	// The names are checked, not resolved: a Colony may name a Policy that
	// does not exist yet, since a Policy can only be created inside an
	// existing Colony (ADR-0009).
	if err := validatePolicyNames(c.GetSpec().GetPolicies()); err != nil {
		return store.Resource{}, err
	}
	spec, err := marshalSpec(c.GetSpec())
	if err != nil {
		return store.Resource{}, err
	}
	r.Spec = spec
	return r, nil
}

func resourceToColony(r store.Resource) (*v1alpha1.Colony, error) {
	spec := &v1alpha1.ColonySpec{}
	if err := unmarshalSpec(r.Spec, spec); err != nil {
		return nil, err
	}
	status := &v1alpha1.ColonyStatus{}
	if err := unmarshalSpec(r.Status, status); err != nil {
		return nil, err
	}
	return &v1alpha1.Colony{
		Metadata: toObjectMeta(r),
		Spec:     spec,
		Status:   status,
	}, nil
}

func (h *ColonyHandler) Apply(ctx context.Context, req *connect.Request[v1alpha1.ApplyColonyRequest]) (*connect.Response[v1alpha1.Colony], error) {
	obj := req.Msg.GetObject()
	if obj == nil {
		return nil, invalidArgument("api: object is required")
	}
	r, err := colonyToResource(obj)
	if err != nil {
		// colonyToResource already returns a typed *connect.Error. Re-wrapping
		// it doubled the code prefix ("invalid_argument: invalid_argument:")
		// and reclassified a marshalSpec failure as the caller's fault.
		return nil, err
	}
	if err := validateName("metadata.name", r.Name); err != nil {
		return nil, err
	}
	if err := authorizeColonyName(ctx, r.Name); err != nil {
		return nil, err
	}
	saved, err := h.store.Apply(ctx, r, req.Msg.IfResourceVersion)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToColony(saved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *ColonyHandler) Get(ctx context.Context, req *connect.Request[v1alpha1.GetColonyRequest]) (*connect.Response[v1alpha1.Colony], error) {
	if err := authorizeColonyName(ctx, req.Msg.Name); err != nil {
		return nil, err
	}
	r, err := h.store.Get(ctx, "Colony", "", req.Msg.Name)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToColony(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *ColonyHandler) List(ctx context.Context, req *connect.Request[v1alpha1.ListColoniesRequest]) (*connect.Response[v1alpha1.ListColoniesResponse], error) {
	opts := toListOptions(req.Msg.Options)
	opts.Colony = "" // Colony is hive-scoped; ignore any caller-supplied colony filter.
	res, err := h.store.List(ctx, "Colony", opts)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	own := principalColony(ctx)
	items := make([]*v1alpha1.Colony, 0, len(res.Items))
	for _, r := range res.Items {
		if own != "" && r.Name != own {
			continue // a colony-bound principal sees only its own Colony
		}
		c, err := resourceToColony(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		items = append(items, c)
	}
	return connect.NewResponse(&v1alpha1.ListColoniesResponse{Items: items, ListMeta: toListMeta(res)}), nil
}

func (h *ColonyHandler) Watch(ctx context.Context, req *connect.Request[v1alpha1.WatchColoniesRequest], stream *connect.ServerStream[v1alpha1.ColonyWatchEvent]) error {
	opts := toListOptions(req.Msg.Options)
	opts.Colony = ""
	ch, err := h.store.Watch(ctx, "Colony", opts, req.Msg.SinceResourceVersion)
	if err != nil {
		return mapStoreErr(err)
	}
	own := principalColony(ctx)
	return watchLoop(ctx, ch, func(ev store.WatchEvent) (*v1alpha1.ColonyWatchEvent, error) {
		if own != "" && ev.Type != store.WatchBookmark && ev.Object.Name != own {
			return nil, nil // watchLoop skips nil events
		}
		out := &v1alpha1.ColonyWatchEvent{Type: toWatchEventType(ev.Type), ResourceVersion: ev.ResourceVersion}
		if ev.Type != store.WatchBookmark {
			c, err := resourceToColony(ev.Object)
			if err != nil {
				return nil, err
			}
			out.Object = c
		}
		return out, nil
	}, stream.Send)
}
