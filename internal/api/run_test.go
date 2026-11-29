package api

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

func runSpec(t *testing.T) *v1alpha1.RunSpec {
	t.Helper()
	input, err := structpb.NewStruct(map[string]any{
		"task": "count", "limit": 1e21, "ratio": 0.1, "empty": map[string]any{}, "list": []any{1, "two", nil},
	})
	if err != nil {
		t.Fatalf("NewStruct: %v", err)
	}
	return &v1alpha1.RunSpec{AgentRef: "bot", Version: "v1", Input: input}
}

func applyRun(h *RunHandler, spec *v1alpha1.RunSpec, want *int64) (*v1alpha1.Run, error) {
	resp, err := h.Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyRunRequest{
		Object:            &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "run-1"}, Spec: spec},
		IfResourceVersion: want,
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func changed(spec *v1alpha1.RunSpec, change func(*v1alpha1.RunSpec)) *v1alpha1.RunSpec {
	out := proto.Clone(spec).(*v1alpha1.RunSpec)
	change(out)
	return out
}

func storedRun(t *testing.T, s store.ResourceStore) *v1alpha1.Run {
	t.Helper()
	r, err := s.Get(context.Background(), "Run", "acme", "run-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	run, err := resourceToRun(r)
	if err != nil {
		t.Fatalf("resourceToRun: %v", err)
	}
	return run
}

// setRunning writes status the way the Scheduler will.
func setRunning(t *testing.T, s store.ResourceStore) {
	t.Helper()
	r, err := s.Get(context.Background(), "Run", "acme", "run-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	r.Status = []byte(`{"phase":"RUN_PHASE_RUNNING","attempt":1}`)
	if _, err := s.ApplyStatus(context.Background(), r, r.ResourceVersion); err != nil {
		t.Fatalf("ApplyStatus: %v", err)
	}
}

func TestRunHandler_OnlyCancelCanChange(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"}, "bot", "other")
	h := NewRunHandler(s)
	spec := runSpec(t)
	if _, err := applyRun(h, spec, nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	setRunning(t, s)
	before := storedRun(t, s)

	otherInput, err := structpb.NewStruct(map[string]any{"task": "delete"})
	if err != nil {
		t.Fatalf("NewStruct: %v", err)
	}
	for name, change := range map[string]func(*v1alpha1.RunSpec){
		"agent":         func(r *v1alpha1.RunSpec) { r.AgentRef = "other" },
		"version":       func(r *v1alpha1.RunSpec) { r.Version = "v2" },
		"input":         func(r *v1alpha1.RunSpec) { r.Input = otherInput },
		"input removed": func(r *v1alpha1.RunSpec) { r.Input = nil },
		"session":       func(r *v1alpha1.RunSpec) { r.SessionRef = "s" },
		"parent":        func(r *v1alpha1.RunSpec) { r.ParentRunRef = "p" },
		"executor hint": func(r *v1alpha1.RunSpec) { r.ExecutorHint = "fast" },
		"cancel and input": func(r *v1alpha1.RunSpec) {
			r.Cancel, r.Input = true, otherInput
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := applyRun(h, changed(spec, change), nil)
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("err = %v, want CodeFailedPrecondition", err)
			}
			if got := storedRun(t, s); !proto.Equal(got, before) {
				t.Fatalf("a refused apply changed the Run: %v", got)
			}
		})
	}

	// Re-applying the same manifest changes nothing, status included.
	same, err := applyRun(h, spec, nil)
	if err != nil {
		t.Fatalf("identical re-apply: %v", err)
	}
	if !proto.Equal(same, before) {
		t.Fatalf("identical re-apply changed the Run: %v", same)
	}

	cancelled, err := applyRun(h, changed(spec, func(r *v1alpha1.RunSpec) { r.Cancel = true }), nil)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !cancelled.Spec.Cancel || cancelled.Metadata.Generation != before.Metadata.Generation+1 {
		t.Fatalf("cancel not stored: %v", cancelled)
	}
	if !proto.Equal(cancelled.Status, before.Status) {
		t.Fatalf("cancel changed the status: %v", cancelled.Status)
	}

	// Cancel is one-way: the original manifest no longer applies.
	for name, want := range map[string]*int64{
		"without a version":        nil,
		"with the current version": &cancelled.Metadata.ResourceVersion,
	} {
		if _, err := applyRun(h, spec, want); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("withdrawing cancel %s: err = %v, want CodeFailedPrecondition", name, err)
		}
	}
	if got := storedRun(t, s); !proto.Equal(got, cancelled) {
		t.Fatalf("a refused withdrawal changed the Run: %v", got)
	}
	again, err := applyRun(h, cancelled.Spec, nil)
	if err != nil {
		t.Fatalf("re-applying the cancelled manifest: %v", err)
	}
	if !proto.Equal(again, cancelled) {
		t.Fatalf("re-applying the cancelled manifest changed the Run: %v", again)
	}
}

func TestRunHandler_CanBeCreatedCancelled(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"}, "bot")
	h := NewRunHandler(s)
	spec := runSpec(t)

	created, err := applyRun(h, changed(spec, func(r *v1alpha1.RunSpec) { r.Cancel = true }), nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !created.Spec.Cancel {
		t.Fatal("cancel not stored")
	}
	if _, err := applyRun(h, spec, nil); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("withdrawing cancel: err = %v, want CodeFailedPrecondition", err)
	}
}

func TestRunHandler_ApplyHonoursIfResourceVersion(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"}, "bot")
	h := NewRunHandler(s)
	spec := runSpec(t)
	missing, none := int64(99), int64(0)

	if _, err := applyRun(h, spec, &missing); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("expecting a version of a missing Run: err = %v, want CodeAborted", err)
	}
	created, err := applyRun(h, spec, &none)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := applyRun(h, spec, &none); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("create-only on an existing Run: err = %v, want CodeAborted", err)
	}

	setRunning(t, s)
	cancel := changed(spec, func(r *v1alpha1.RunSpec) { r.Cancel = true })
	stale := created.Metadata.ResourceVersion
	if _, err := applyRun(h, cancel, &stale); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale version: err = %v, want CodeAborted", err)
	}
	current := storedRun(t, s).Metadata.ResourceVersion
	if _, err := applyRun(h, cancel, &current); err != nil {
		t.Fatalf("current version: %v", err)
	}
}

// interleavedStore runs a competing write just before each Apply, after the
// handler has done its read.
type interleavedStore struct {
	*store.MemoryStore
	before func()
}

func (s *interleavedStore) Apply(ctx context.Context, r store.Resource, want *int64) (store.Resource, error) {
	if r.Kind == "Run" && s.before != nil {
		s.before()
	}
	return s.MemoryStore.Apply(ctx, r, want)
}

func TestRunHandler_ApplyRacingOtherWriters(t *testing.T) {
	setup := func(t *testing.T) (*interleavedStore, *RunHandler, *v1alpha1.RunSpec) {
		s := &interleavedStore{MemoryStore: store.NewMemoryStore()}
		seed(t, s, []string{"acme"}, "bot")
		return s, NewRunHandler(s), runSpec(t)
	}
	cancelled := func(r *v1alpha1.RunSpec) { r.Cancel = true }

	t.Run("a status update does not fail a cancel", func(t *testing.T) {
		s, h, spec := setup(t)
		if _, err := applyRun(h, spec, nil); err != nil {
			t.Fatalf("create: %v", err)
		}
		writes := 0
		s.before = func() {
			if writes++; writes <= 3 {
				setRunning(t, s.MemoryStore)
			}
		}
		if _, err := applyRun(h, changed(spec, cancelled), nil); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		got := storedRun(t, s)
		if !got.Spec.Cancel || got.Status.Phase != v1alpha1.RunPhase_RUN_PHASE_RUNNING {
			t.Fatalf("lost an update: %v", got)
		}
	})

	t.Run("a cancel made meanwhile is not withdrawn", func(t *testing.T) {
		s, h, spec := setup(t)
		if _, err := applyRun(h, spec, nil); err != nil {
			t.Fatalf("create: %v", err)
		}
		s.before = func() {
			s.before = nil
			if _, err := applyRun(h, changed(spec, cancelled), nil); err != nil {
				t.Fatalf("competing cancel: %v", err)
			}
		}
		_, err := applyRun(h, spec, nil)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("err = %v, want CodeFailedPrecondition", err)
		}
		if !storedRun(t, s).Spec.Cancel {
			t.Fatal("cancel was withdrawn")
		}
	})

	t.Run("retries are bounded", func(t *testing.T) {
		s, h, spec := setup(t)
		if _, err := applyRun(h, spec, nil); err != nil {
			t.Fatalf("create: %v", err)
		}
		writes := 0
		s.before = func() { writes++; setRunning(t, s.MemoryStore) }
		_, err := applyRun(h, changed(spec, cancelled), nil)
		if connect.CodeOf(err) != connect.CodeAborted || writes != maxApplyAttempts {
			t.Fatalf("err = %v after %d writes, want CodeAborted after %d", err, writes, maxApplyAttempts)
		}
	})

	t.Run("a create cannot overwrite a Run created meanwhile", func(t *testing.T) {
		s, h, spec := setup(t)
		other := changed(spec, func(r *v1alpha1.RunSpec) { r.Version = "theirs" })
		s.before = func() {
			s.before = nil
			if _, err := applyRun(h, other, nil); err != nil {
				t.Fatalf("competing create: %v", err)
			}
		}
		_, err := applyRun(h, spec, nil)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("err = %v, want CodeFailedPrecondition", err)
		}
		if got := storedRun(t, s); got.Spec.Version != "theirs" {
			t.Fatalf("spec was overwritten: %v", got.Spec)
		}
	})
}
