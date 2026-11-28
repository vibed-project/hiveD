package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

// RunHandler implements hivedv1alpha1connect.RunServiceHandler. Apply
// persists a Run as RUN_PHASE_PENDING with attempt 0; the Scheduler owns
// every later transition and is the only writer of RunStatus.
type RunHandler struct {
	store store.ResourceStore
}

func NewRunHandler(s store.ResourceStore) *RunHandler {
	return &RunHandler{store: s}
}

func runToResource(r *v1alpha1.Run) (store.Resource, error) {
	res, err := resourceFromMeta("Run", r.GetMetadata())
	if err != nil {
		return store.Resource{}, err
	}
	if r.GetSpec().GetAgentRef() == "" {
		return store.Resource{}, invalidArgument("api: spec.agent_ref is required")
	}
	spec, err := marshalSpec(r.GetSpec())
	if err != nil {
		return store.Resource{}, err
	}
	res.Spec = spec

	// A freshly-applied Run always starts PENDING at attempt 0; the caller
	// does not get to set any initial status. The Scheduler advances it.
	status, err := marshalSpec(&v1alpha1.RunStatus{Phase: v1alpha1.RunPhase_RUN_PHASE_PENDING})
	if err != nil {
		return store.Resource{}, err
	}
	res.Status = status
	return res, nil
}

func resourceToRun(r store.Resource) (*v1alpha1.Run, error) {
	spec := &v1alpha1.RunSpec{}
	if err := unmarshalSpec(r.Spec, spec); err != nil {
		return nil, err
	}
	status := &v1alpha1.RunStatus{}
	if err := unmarshalSpec(r.Status, status); err != nil {
		return nil, err
	}
	return &v1alpha1.Run{Metadata: toObjectMeta(r), Spec: spec, Status: status}, nil
}

func (h *RunHandler) Apply(ctx context.Context, req *connect.Request[v1alpha1.ApplyRunRequest]) (*connect.Response[v1alpha1.Run], error) {
	obj := req.Msg.GetObject()
	if obj == nil {
		return nil, invalidArgument("api: object is required")
	}
	r, err := runToResource(obj)
	if err != nil {
		return nil, err
	}
	if err := scopeColonyResource(ctx, h.store, &r); err != nil {
		return nil, err
	}
	if err := requireExists(ctx, h.store, "Agent", r.Colony, obj.GetSpec().GetAgentRef(), "spec.agent_ref"); err != nil {
		return nil, err
	}
	saved, err := h.store.Apply(ctx, r, req.Msg.IfResourceVersion)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToRun(saved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *RunHandler) Get(ctx context.Context, req *connect.Request[v1alpha1.GetRunRequest]) (*connect.Response[v1alpha1.Run], error) {
	colony, err := scopeColony(ctx, req.Msg.Colony)
	if err != nil {
		return nil, err
	}
	r, err := h.store.Get(ctx, "Run", colony, req.Msg.Name)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out, err := resourceToRun(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *RunHandler) List(ctx context.Context, req *connect.Request[v1alpha1.ListRunsRequest]) (*connect.Response[v1alpha1.ListRunsResponse], error) {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return nil, err
	}
	res, err := h.store.List(ctx, "Run", opts)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	items := make([]*v1alpha1.Run, 0, len(res.Items))
	for _, r := range res.Items {
		run, err := resourceToRun(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		items = append(items, run)
	}
	return connect.NewResponse(&v1alpha1.ListRunsResponse{Items: items, ListMeta: toListMeta(res)}), nil
}

func (h *RunHandler) Watch(ctx context.Context, req *connect.Request[v1alpha1.WatchRunsRequest], stream *connect.ServerStream[v1alpha1.RunWatchEvent]) error {
	opts, err := scopeListOptions(ctx, toListOptions(req.Msg.Options))
	if err != nil {
		return err
	}
	ch, err := h.store.Watch(ctx, "Run", opts, req.Msg.SinceResourceVersion)
	if err != nil {
		return mapStoreErr(err)
	}
	return watchLoop(ctx, ch, func(ev store.WatchEvent) (*v1alpha1.RunWatchEvent, error) {
		out := &v1alpha1.RunWatchEvent{Type: toWatchEventType(ev.Type), ResourceVersion: ev.ResourceVersion}
		if ev.Type != store.WatchBookmark {
			run, err := resourceToRun(ev.Object)
			if err != nil {
				return nil, err
			}
			out.Object = run
		}
		return out, nil
	}, stream.Send)
}

// Logs is the operator-facing log stream. It needs an Executor to read
// Cell output from and a Scheduler to know the Run's current Cell; until
// both exist it is honest about that rather than returning an empty stream.
func (h *RunHandler) Logs(_ context.Context, _ *connect.Request[v1alpha1.RunLogsRequest], _ *connect.ServerStream[v1alpha1.RunLogChunk]) error {
	return connect.NewError(connect.CodeUnimplemented, errors.New("api: Run logs are not available until the Executor and Scheduler exist"))
}
