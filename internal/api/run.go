package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// RunHandler implements hivedv1alpha1connect.RunServiceHandler. Apply
// persists a new Run as RUN_PHASE_PENDING with attempt 0; the Scheduler owns
// every later transition and is the only writer of RunStatus. After creation
// only spec.cancel may change, and only from unset to set.
type RunHandler struct {
	store store.ResourceStore
	// cells serves Logs; nil on a Keeper without an Executor (logs.go).
	cells LogSource
	// logPoll is how often a log follower looks for the next attempt.
	logPoll time.Duration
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
	// The status only takes effect when the Run is created: an update keeps
	// the stored one, so on_behalf_of is set once.
	onBehalfOf, err := h.onBehalfOf(ctx, r.Colony, obj.GetSpec().GetAgentRef())
	if err != nil {
		return nil, err
	}
	if r.Status, err = marshalSpec(&v1alpha1.RunStatus{
		Phase: v1alpha1.RunPhase_RUN_PHASE_PENDING, OnBehalfOf: runs.PersonProto(onBehalfOf),
	}); err != nil {
		return nil, err
	}
	saved, err := h.apply(ctx, r, obj.GetSpec(), req.Msg.IfResourceVersion)
	if err != nil {
		return nil, err
	}
	out, err := resourceToRun(saved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

// onBehalfOf is the person a new Run acts for: the signed-in person creating
// it, else the person its Agent is bound to, else nobody. It comes from the
// verified caller and stored state only, never from the request.
func (h *RunHandler) onBehalfOf(ctx context.Context, colony, agent string) (identity.Person, error) {
	if p, _ := identity.PrincipalFromContext(ctx); !p.Person.IsZero() {
		return p.Person, nil
	}
	res, err := h.store.Get(ctx, "Agent", colony, agent)
	if err != nil {
		return identity.Person{}, mapStoreErr(err)
	}
	a, err := resourceToAgent(res)
	if err != nil {
		return identity.Person{}, connect.NewError(connect.CodeInternal, err)
	}
	return runs.PersonFrom(a.GetSpec().GetOnBehalfOf()), nil
}

// maxApplyAttempts bounds the retries when a Run changes between the read
// and the write, as it does when its status is updated.
const maxApplyAttempts = 10

// apply creates a Run, or updates one whose spec at most gains cancel.
// The write is conditional on the version that was checked, so a concurrent
// create or update cannot slip a different spec in between. want is the
// caller's own precondition and is never retried.
func (h *RunHandler) apply(ctx context.Context, r store.Resource, spec *v1alpha1.RunSpec, want *int64) (store.Resource, error) {
	for attempt := 1; ; attempt++ {
		var version int64 // 0: the Run must not exist yet
		current, err := h.store.Get(ctx, "Run", r.Colony, r.Name)
		exists := err == nil
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return store.Resource{}, mapStoreErr(err)
		}
		if exists {
			version = current.ResourceVersion
		}
		if want != nil && *want != version {
			return store.Resource{}, mapStoreErr(fmt.Errorf("%w: Run/%s/%s", store.ErrConflict, r.Colony, r.Name))
		}
		if exists {
			if err := checkRunSpecUpdate(current.Spec, spec); err != nil {
				return store.Resource{}, err
			}
		}

		saved, err := h.store.Apply(ctx, r, &version)
		if errors.Is(err, store.ErrConflict) && want == nil && attempt < maxApplyAttempts {
			continue
		}
		if err != nil {
			return store.Resource{}, mapStoreErr(err)
		}
		return saved, nil
	}
}

// checkRunSpecUpdate refuses an update that does anything but request
// cancellation. A Run may already be executing its spec, so a different one
// needs a new Run. Cancel is one-way, so that re-applying an older manifest
// cannot silently withdraw the request. Whole messages are compared, so
// fields added later are covered too.
func checkRunSpecUpdate(stored []byte, next *v1alpha1.RunSpec) error {
	before := &v1alpha1.RunSpec{}
	if err := unmarshalSpec(stored, before); err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	after, ok := proto.Clone(next).(*v1alpha1.RunSpec)
	if !ok {
		return connect.NewError(connect.CodeInternal, errors.New("api: cannot copy Run spec"))
	}
	if before.Cancel && !after.Cancel {
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("api: spec.cancel cannot be withdrawn once set; keep it set, or create a new Run"))
	}
	before.Cancel, after.Cancel = false, false
	if !proto.Equal(before, after) {
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("api: only spec.cancel can change after a Run is created; create a new Run instead"))
	}
	return nil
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
