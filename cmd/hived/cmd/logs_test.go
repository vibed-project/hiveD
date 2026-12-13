package cmd

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

// scriptedRuns serves Logs from a fixed list of chunks, and then blocks until
// the client goes away when block is set.
type scriptedRuns struct {
	v1alpha1connect.UnimplementedRunServiceHandler
	chunks []*v1alpha1.RunLogChunk
	block  bool
	got    chan *v1alpha1.RunLogsRequest
}

func (s *scriptedRuns) Logs(ctx context.Context, req *connect.Request[v1alpha1.RunLogsRequest], stream *connect.ServerStream[v1alpha1.RunLogChunk]) error {
	s.got <- req.Msg
	for _, c := range s.chunks {
		if err := stream.Send(c); err != nil {
			return err
		}
	}
	if s.block {
		<-ctx.Done()
	}
	return nil
}

func serveRuns(t *testing.T, h *scriptedRuns) v1alpha1connect.RunServiceClient {
	t.Helper()
	h.got = make(chan *v1alpha1.RunLogsRequest, 1)
	_, handler := v1alpha1connect.NewRunServiceHandler(h)
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.Start()
	t.Cleanup(srv.Close)
	return v1alpha1connect.NewRunServiceClient(srv.Client(), srv.URL)
}

func chunk(attempt int32, ref, data string) *v1alpha1.RunLogChunk {
	return &v1alpha1.RunLogChunk{Attempt: attempt, CellRef: ref, Data: []byte(data)}
}

func TestPrintLogsMarksEachAttempt(t *testing.T) {
	h := &scriptedRuns{chunks: []*v1alpha1.RunLogChunk{
		chunk(1, "c1", ""), chunk(1, "c1", "starting\nhalf a li"), chunk(1, "c1", "ne"),
		chunk(2, "c2", ""), chunk(2, "c2", "resumed\n"),
		chunk(3, "c3", ""), // printed nothing
	}}
	client := serveRuns(t, h)
	var out, marks bytes.Buffer
	if err := printLogs(context.Background(), client, "acme", "r1", true, &out, &marks); err != nil {
		t.Fatal(err)
	}
	if req := <-h.got; req.GetColony() != "acme" || req.GetName() != "r1" || !req.GetFollow() {
		t.Fatalf("request = %v", req)
	}
	if want := "starting\nhalf a line\nresumed\n"; out.String() != want {
		t.Fatalf("stdout = %q, want %q", out.String(), want)
	}
	want := "==> attempt 1 (cell c1) <==\n==> attempt 2 (cell c2) <==\n==> attempt 3 (cell c3) <==\n"
	if marks.String() != want {
		t.Fatalf("stderr = %q, want %q", marks.String(), want)
	}
}

func TestPrintLogsStopsWhenCancelled(t *testing.T) {
	h := &scriptedRuns{chunks: []*v1alpha1.RunLogChunk{chunk(1, "c1", ""), chunk(1, "c1", "tick\n")}, block: true}
	client := serveRuns(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	var out, marks bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- printLogs(ctx, client, "acme", "r1", true, &out, &marks) }()
	<-h.got
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("printLogs did not stop")
	}
}

func TestPrintLogsReportsServerErrors(t *testing.T) {
	// A server that serves no RunService at all.
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	client := v1alpha1connect.NewRunServiceClient(srv.Client(), srv.URL)
	var out, marks bytes.Buffer
	if err := printLogs(context.Background(), client, "acme", "r1", false, &out, &marks); err == nil {
		t.Fatal("no error from a server without RunService")
	}
}
