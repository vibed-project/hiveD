package scheduler_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/scheduler"
)

func TestEarlierAttemptsAreKeptUntilTheRunEnds(t *testing.T) {
	h, d := started(t)
	if err := h.exec.Exit(d.cell, 1); err != nil {
		t.Fatal(err)
	}
	h.tick() // attempt 1 lost
	h.tick() // attempt 2 provisioned
	second := h.droneIn("r1", 2)
	second.mustBootstrap()
	for range 3 {
		h.tick()
	}
	if got := h.keptAttempts(); !slices.Equal(got, []int32{1, 2}) {
		t.Fatalf("kept attempts %v while the Run is running", got)
	}

	if err := second.finish(succeeded, "42"); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.Exit(second.cell, 0); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.expect("r1", succeeded, 2)
	if got := h.keptAttempts(); len(got) != 0 {
		t.Fatalf("kept attempts %v after the Run ended, with no retention", got)
	}
}

func TestCellRetention(t *testing.T) {
	t.Run("finished run", func(t *testing.T) {
		h := newHarness(t)
		h.retention = 5 * time.Minute
		h.restart()
		h.apply("AgentVersion", "acme", "bot-v1", version())
		h.newRun("r1")
		h.tick()
		first := h.droneIn("r1", 1)
		if err := h.exec.Exit(first.cell, 1); err != nil {
			t.Fatal(err)
		}
		h.tick()
		h.tick()
		second := h.droneIn("r1", 2)
		second.mustBootstrap()
		if err := second.finish(succeeded, "42"); err != nil {
			t.Fatal(err)
		}

		// The finished Drone still gets its exit grace, and is then stopped.
		h.tick()
		h.oneCell(2)
		h.clock.advance(11 * time.Second)
		h.tick()
		for _, c := range h.cells() {
			if c.Status.State != executor.StateExited {
				t.Fatalf("cells = %+v, want all stopped", h.cells())
			}
		}
		if got := h.keptAttempts(); !slices.Equal(got, []int32{1, 2}) {
			t.Fatalf("kept attempts %v within the retention", got)
		}

		h.clock.advance(5 * time.Minute)
		h.tick()
		if got := h.keptAttempts(); len(got) != 0 {
			t.Fatalf("kept attempts %v after the retention", got)
		}
	})

	t.Run("run the keeper ended", func(t *testing.T) {
		h := newHarness(t)
		h.retention = time.Hour
		h.restart()
		h.apply("AgentVersion", "acme", "bot-v1", version())
		h.newRun("r1")
		h.tick()
		h.droneIn("r1", 1).mustBootstrap()
		h.cancelRun("r1")
		h.tick()
		h.clock.advance(31 * time.Second) // the Drone ignores the cancel
		h.tick()
		h.expect("r1", cancelled, 1)
		// Stopped at once, and kept.
		if c := h.cells(); len(c) != 1 || c[0].Status.State != executor.StateExited {
			t.Fatalf("cells = %+v, want the stopped Cell kept", c)
		}
		h.clock.advance(time.Hour)
		h.tick()
		if c := h.cells(); len(c) != 0 {
			t.Fatalf("cells = %+v after the retention", c)
		}
	})

	t.Run("negative is refused", func(t *testing.T) {
		h := newHarness(t)
		_, err := scheduler.New(context.Background(), scheduler.Config{KeeperURL: keeperURL, CellRetention: -time.Second},
			h.store, h.store, h.exec, h.issuer, quiet())
		if err == nil {
			t.Fatal("accepted a negative retention")
		}
	})
}

func TestSweepStopsButKeepsEarlierAttempts(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	// A Cell of an earlier attempt that is somehow still running, as after a
	// Keeper crash between recording attempt 2 and stopping attempt 1.
	if err := h.exec.Exit(d.cell, 1); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.tick()
	h.droneIn("r1", 2).mustBootstrap()
	// Replace the stopped first Cell with a running one.
	if err := h.exec.Executor.Destroy(context.Background(), d.cell); err != nil {
		t.Fatal(err)
	}
	if _, err := h.exec.Executor.Provision(context.Background(), executor.CellSpec{
		ID: executor.CellID{Colony: "acme", Run: "r1", RunUID: h.run("r1").Resource.UID, Attempt: 1}, Image: "x",
	}); err != nil {
		t.Fatal(err)
	}

	h.tick()
	h.oneCell(2)
	if got := h.keptAttempts(); !slices.Equal(got, []int32{1, 2}) {
		t.Fatalf("kept attempts %v, want the stray first Cell stopped and kept", got)
	}
}

// logReader collects a Run's log stream in the background.
type logReader struct {
	chunks chan *v1alpha1.RunLogChunk
	done   chan error
}

func (h *harness) followLogs(ctx context.Context, run string) *logReader {
	h.t.Helper()
	client := v1alpha1connect.NewRunServiceClient(http.DefaultClient, h.server.URL)
	req := connect.NewRequest(&v1alpha1.RunLogsRequest{Colony: "acme", Name: run, Follow: true})
	req.Header().Set("Authorization", "Bearer "+h.operator)
	stream, err := client.Logs(ctx, req)
	if err != nil {
		h.t.Fatal(err)
	}
	lr := &logReader{chunks: make(chan *v1alpha1.RunLogChunk, 100), done: make(chan error, 1)}
	go func() {
		defer close(lr.chunks)
		for stream.Receive() {
			lr.chunks <- stream.Msg()
		}
		lr.done <- stream.Err()
	}()
	return lr
}

// await reads chunks until the text has arrived and returns them.
func (lr *logReader) await(t *testing.T, text string) []*v1alpha1.RunLogChunk {
	t.Helper()
	var got []*v1alpha1.RunLogChunk
	var data strings.Builder
	timeout := time.After(10 * time.Second)
	for {
		select {
		case c, ok := <-lr.chunks:
			if !ok {
				t.Fatalf("stream ended before %q; got %q", text, data.String())
			}
			got = append(got, c)
			data.Write(c.GetData())
			if strings.Contains(data.String(), text) {
				return got
			}
		case <-timeout:
			t.Fatalf("no %q within 10s; got %q", text, data.String())
		}
	}
}

func TestFollowSurvivesAReprovision(t *testing.T) {
	h, first := started(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logs := h.followLogs(ctx, "r1")

	first.mustBootstrap()
	if err := h.exec.WriteLog(first.cell, "one\n"); err != nil {
		t.Fatal(err)
	}
	head := logs.await(t, "one\n")
	if head[0].GetAttempt() != 1 || len(head[0].GetData()) != 0 || head[0].GetCellRef() != first.cell.Ref {
		t.Fatalf("first chunk = %v, want the empty start of attempt 1", head[0])
	}

	// The Cell dies. The Scheduler gives the Run a new one.
	if err := h.exec.Exit(first.cell, 137); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.tick()
	second := h.droneIn("r1", 2)
	second.mustBootstrap()
	if err := h.exec.WriteLog(second.cell, "two\n"); err != nil {
		t.Fatal(err)
	}
	more := logs.await(t, "two\n")
	start := slices.IndexFunc(more, func(c *v1alpha1.RunLogChunk) bool { return c.GetAttempt() == 2 })
	if start < 0 || len(more[start].GetData()) != 0 || more[start].GetCellRef() != second.cell.Ref {
		t.Fatalf("chunks = %v, want attempt 2 to start with an empty chunk", more)
	}

	// The Run ends, and the stream with it.
	if err := second.finish(succeeded, "42"); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.Exit(second.cell, 0); err != nil {
		t.Fatal(err)
	}
	h.tick()
	select {
	case err := <-logs.done:
		if err != nil {
			t.Fatalf("stream ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end with the Run")
	}
}

func TestLogsOfEarlierAttemptsWithoutFollow(t *testing.T) {
	h, first := started(t)
	if err := h.exec.WriteLog(first.cell, "one\n"); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.Exit(first.cell, 1); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.tick()
	second := h.droneIn("r1", 2)
	if err := h.exec.WriteLog(second.cell, "two\n"); err != nil {
		t.Fatal(err)
	}

	client := v1alpha1connect.NewRunServiceClient(http.DefaultClient, h.server.URL)
	req := connect.NewRequest(&v1alpha1.RunLogsRequest{Colony: "acme", Name: "r1"})
	req.Header().Set("Authorization", "Bearer "+h.operator)
	stream, err := client.Logs(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for stream.Receive() {
		c := stream.Msg()
		got = append(got, string(rune('0'+c.GetAttempt()))+":"+string(c.GetData()))
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"1:", "1:one\n", "2:", "2:two\n"}; !slices.Equal(got, want) {
		t.Fatalf("chunks = %q, want %q", got, want)
	}
}
