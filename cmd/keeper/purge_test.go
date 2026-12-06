package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/store"
)

func TestPurgeToolCallsDeletesOldRecordsAndStops(t *testing.T) {
	s := store.NewMemoryStore()
	ctx := context.Background()
	if _, _, err := s.BeginToolCall(ctx, store.ToolCall{RunUID: "u", Step: 1, CallID: "a", Tool: "t", Fingerprint: "f"}); err != nil {
		t.Fatal(err)
	}
	// A retention of nothing makes every record old.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		purgeToolCalls(runCtx, s, -time.Hour, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, created, _ := s.BeginToolCall(ctx, store.ToolCall{RunUID: "u", Step: 1, CallID: "a", Tool: "t", Fingerprint: "f"}); created {
			break // the old record is gone
		}
		if time.Now().After(deadline) {
			t.Fatal("the old record was not purged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the purge loop did not stop")
	}
}
