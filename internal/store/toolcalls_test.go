package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sampleCall(run string, step int64, id string) ToolCall {
	return ToolCall{
		RunUID: run, Step: step, CallID: id, Colony: "acme", Run: "r1", Attempt: 1,
		Tool: "files__read", Fingerprint: "fp-" + id,
	}
}

// runToolCallStoreConformance is the ToolCallStore contract both stores
// satisfy. Run UIDs are unique per subtest, so a shared database needs no
// reset.
func runToolCallStoreConformance(t *testing.T, s ToolCallStore) {
	t.Helper()
	ctx := context.Background()

	t.Run("the first begin creates and a repeat returns the earlier record", func(t *testing.T) {
		run := newUID()
		c, created, err := s.BeginToolCall(ctx, sampleCall(run, 3, "call_1"))
		if err != nil || !created || c.State != ToolCallStarted || c.StartedAt.IsZero() {
			t.Fatalf("first begin: %+v, created=%v, %v", c, created, err)
		}
		again := sampleCall(run, 3, "call_1")
		again.Attempt = 2
		again.Fingerprint = "something else"
		got, created, err := s.BeginToolCall(ctx, again)
		if err != nil || created {
			t.Fatalf("repeat: created=%v, %v", created, err)
		}
		// The earlier record is returned as it was, not overwritten.
		if got.Attempt != 1 || got.Fingerprint != "fp-call_1" || got.State != ToolCallStarted {
			t.Fatalf("repeat returned %+v", got)
		}
	})

	t.Run("the key is run, step and call id", func(t *testing.T) {
		run := newUID()
		for _, c := range []ToolCall{sampleCall(run, 1, "a"), sampleCall(run, 2, "a"), sampleCall(run, 1, "b"), sampleCall(newUID(), 1, "a")} {
			if _, created, err := s.BeginToolCall(ctx, c); err != nil || !created {
				t.Fatalf("%s/%d/%s: created=%v, %v", c.RunUID, c.Step, c.CallID, created, err)
			}
		}
	})

	t.Run("a started call finishes once, and a repeat sees the result", func(t *testing.T) {
		run := newUID()
		if _, _, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishToolCall(ctx, run, 1, "a", ToolCallCompleted, []byte(`{"text":"hi"}`), true); err != nil {
			t.Fatal(err)
		}
		got, created, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a"))
		if err != nil || created {
			t.Fatalf("repeat: created=%v, %v", created, err)
		}
		if got.State != ToolCallCompleted || string(got.Result) != `{"text":"hi"}` || !got.IsError || got.FinishedAt.IsZero() {
			t.Fatalf("repeat returned %+v", got)
		}
		// A finished record never changes.
		for _, state := range []ToolCallState{ToolCallCompleted, ToolCallUnknown} {
			if err := s.FinishToolCall(ctx, run, 1, "a", state, []byte(`{}`), false); !errors.Is(err, ErrNotFound) {
				t.Errorf("second finish as %s: %v, want ErrNotFound", state, err)
			}
		}
		got, _, _ = s.BeginToolCall(ctx, sampleCall(run, 1, "a"))
		if string(got.Result) != `{"text":"hi"}` {
			t.Fatalf("a refused finish changed the result: %+v", got)
		}
	})

	t.Run("an unknown outcome is recorded and stays", func(t *testing.T) {
		run := newUID()
		if _, _, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishToolCall(ctx, run, 1, "a", ToolCallUnknown, nil, true); err != nil {
			t.Fatal(err)
		}
		got, created, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a"))
		if err != nil || created || got.State != ToolCallUnknown {
			t.Fatalf("repeat: %+v, created=%v, %v", got, created, err)
		}
	})

	t.Run("finishing refuses what it cannot apply", func(t *testing.T) {
		run := newUID()
		if err := s.FinishToolCall(ctx, run, 1, "none", ToolCallCompleted, nil, false); !errors.Is(err, ErrNotFound) {
			t.Errorf("no such call: %v", err)
		}
		if _, _, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); err != nil {
			t.Fatal(err)
		}
		for _, state := range []ToolCallState{ToolCallStarted, "", "bogus"} {
			if err := s.FinishToolCall(ctx, run, 1, "a", state, nil, false); !errors.Is(err, ErrInvalidToolCall) {
				t.Errorf("finish as %q: %v, want ErrInvalidToolCall", state, err)
			}
		}
		if got, _, _ := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); got.State != ToolCallStarted {
			t.Fatalf("a refused finish changed the state: %+v", got)
		}
	})

	t.Run("a record needs its key and a tool", func(t *testing.T) {
		for name, c := range map[string]ToolCall{
			"no run":         {Step: 1, CallID: "a", Tool: "t", Fingerprint: "f"},
			"no call id":     {RunUID: newUID(), Step: 1, Tool: "t", Fingerprint: "f"},
			"negative step":  {RunUID: newUID(), Step: -1, CallID: "a", Tool: "t", Fingerprint: "f"},
			"no tool":        {RunUID: newUID(), Step: 1, CallID: "a", Fingerprint: "f"},
			"no fingerprint": {RunUID: newUID(), Step: 1, CallID: "a", Tool: "t"},
		} {
			if _, _, err := s.BeginToolCall(ctx, c); !errors.Is(err, ErrInvalidToolCall) {
				t.Errorf("%s: %v, want ErrInvalidToolCall", name, err)
			}
		}
	})

	t.Run("concurrent begins create exactly one", func(t *testing.T) {
		run := newUID()
		var created atomic.Int32
		var wg sync.WaitGroup
		for range 30 {
			wg.Go(func() {
				_, ok, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a"))
				if err != nil {
					t.Error(err)
				}
				if ok {
					created.Add(1)
				}
			})
		}
		wg.Wait()
		if n := created.Load(); n != 1 {
			t.Fatalf("%d begins created the call, want 1", n)
		}
	})

	t.Run("purge deletes old records only", func(t *testing.T) {
		run := newUID()
		if _, _, err := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); err != nil {
			t.Fatal(err)
		}
		if n, err := s.PurgeToolCalls(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
			t.Fatalf("purge of nothing old: %d, %v", n, err)
		}
		if _, created, _ := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); created {
			t.Fatal("a recent record was purged")
		}
		if n, err := s.PurgeToolCalls(ctx, time.Now().Add(time.Hour)); err != nil || n < 1 {
			t.Fatalf("purge of everything: %d, %v", n, err)
		}
		if _, created, _ := s.BeginToolCall(ctx, sampleCall(run, 1, "a")); !created {
			t.Fatal("a purged record is still there")
		}
	})
}

func TestMemoryStore_ToolCallStoreConformance(t *testing.T) {
	runToolCallStoreConformance(t, NewMemoryStore())
}
