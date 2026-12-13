package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/fake"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

type logsEnv struct {
	rs    store.ResourceStore
	cells *fake.Executor
	srv   *httptest.Server
	// Authorization header values.
	acme, hive, runTok string
}

func newLogsEnv(t *testing.T, withExecutor bool) *logsEnv {
	t.Helper()
	rs := store.NewMemoryStore()
	seed(t, rs, []string{"acme", "other"}, "bot")
	for _, c := range []string{"acme", "other"} {
		if _, err := NewRunHandler(rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyRunRequest{
			Object: &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: c, Name: "run-1"}, Spec: &v1alpha1.RunSpec{AgentRef: "bot"}},
		})); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier("test", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	issuer := identity.NewIssuer("test", key)
	tok := func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + s
	}
	env := &logsEnv{
		rs:    rs,
		cells: fake.New(),
		acme:  tok(issuer.Operator(identity.OperatorGrant{Subject: "alice", Colony: "acme", TTL: time.Hour})),
		hive:  tok(issuer.Operator(identity.OperatorGrant{Subject: "root", AllColonies: true, TTL: time.Hour})),
		runTok: tok(issuer.Run(identity.RunGrant{
			Colony: "acme", Run: "run-1", Attempt: 1, TTL: time.Hour,
		})),
	}
	var opts []Option
	if withExecutor {
		opts = append(opts, WithRunLogs(env.cells))
	}
	env.srv = httptest.NewServer(NewHandler(rs, rs, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, opts...))
	t.Cleanup(env.srv.Close)
	return env
}

// cell starts a fake Cell for an attempt of a Run and writes text to it.
func (e *logsEnv) cell(t *testing.T, colony, run, uid string, attempt int32, text string) executor.CellHandle {
	t.Helper()
	if uid == "" {
		r, err := runs.Get(context.Background(), e.rs, colony, run)
		if err != nil {
			t.Fatal(err)
		}
		uid = r.Resource.UID
	}
	h, err := e.cells.Provision(context.Background(), executor.CellSpec{
		ID: executor.CellID{Colony: colony, Run: run, RunUID: uid, Attempt: attempt}, Image: "drone",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cells.WriteLog(h, text); err != nil {
		t.Fatal(err)
	}
	return h
}

func (e *logsEnv) end(t *testing.T, colony, run string) {
	t.Helper()
	_, err := runs.Update(context.Background(), e.rs, colony, run, func(r *runs.Run) error {
		r.Status.Phase = v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED
		r.Status.FinishedAt = timestamppb.Now()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// read returns the stream as "attempt:data" strings.
func (e *logsEnv) read(ctx context.Context, auth string, msg *v1alpha1.RunLogsRequest) ([]string, error) {
	client := v1alpha1connect.NewRunServiceClient(http.DefaultClient, e.srv.URL)
	stream, err := client.Logs(ctx, withAuth(connect.NewRequest(msg), auth))
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	var out []string
	for stream.Receive() {
		c := stream.Msg()
		out = append(out, strconv.Itoa(int(c.GetAttempt()))+":"+string(c.GetData()))
	}
	return out, stream.Err()
}

// byAttempt joins the text of each attempt's chunks.
func byAttempt(chunks []string) map[int]string {
	out := map[int]string{}
	for _, c := range chunks {
		attempt, data, _ := strings.Cut(c, ":")
		n, _ := strconv.Atoi(attempt)
		out[n] += data
	}
	return out
}

func TestLogsReadsEveryAttemptInOrder(t *testing.T) {
	e := newLogsEnv(t, true)
	second := e.cell(t, "acme", "run-1", "", 2, "two\n")
	first := e.cell(t, "acme", "run-1", "", 1, "one\n")
	for _, h := range []executor.CellHandle{first, second} {
		if err := e.cells.Exit(h, 0); err != nil {
			t.Fatal(err)
		}
	}
	// Neither another Colony's nor an earlier Run's Cells of that name.
	e.cell(t, "other", "run-1", "", 1, "other colony\n")
	e.cell(t, "acme", "run-1", "uid-of-an-earlier-run-1", 1, "earlier run\n")
	// Nor a Cell of another Colony whose labels claim this Run's UID.
	acme, err := runs.Get(context.Background(), e.rs, "acme", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	e.cell(t, "other", "run-1", acme.Resource.UID, 3, "forged\n")

	got, err := e.read(context.Background(), e.acme, &v1alpha1.RunLogsRequest{Name: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1:", "1:one\n", "2:", "2:two\n"}; !slices.Equal(got, want) {
		t.Fatalf("chunks = %q, want %q", got, want)
	}
}

func TestLogsFollowEndsWithTheRun(t *testing.T) {
	e := newLogsEnv(t, true)
	h := e.cell(t, "acme", "run-1", "", 1, "working\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan []string, 1)
	go func() {
		got, err := e.read(ctx, e.acme, &v1alpha1.RunLogsRequest{Name: "run-1", Follow: true})
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()
	time.Sleep(50 * time.Millisecond)
	if err := e.cells.WriteLog(h, "done\n"); err != nil {
		t.Fatal(err)
	}
	e.end(t, "acme", "run-1")
	if err := e.cells.Exit(h, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		// How the text is cut into chunks is up to the reader.
		if text := byAttempt(got); text[1] != "working\ndone\n" || len(text) != 1 || got[0] != "1:" {
			t.Fatalf("chunks = %q", got)
		}
	case <-ctx.Done():
		t.Fatal("follow did not end with the Run")
	}
}

func TestLogsFollowOfARemovedCellEndsQuietly(t *testing.T) {
	e := newLogsEnv(t, true)
	h := e.cell(t, "acme", "run-1", "", 1, "working\n")
	e.end(t, "acme", "run-1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.read(ctx, e.acme, &v1alpha1.RunLogsRequest{Name: "run-1", Follow: true})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := e.cells.Destroy(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow ended with %v", err)
		}
	case <-ctx.Done():
		t.Fatal("follow did not end")
	}
}

func TestLogsRefusals(t *testing.T) {
	cases := []struct {
		name         string
		withExecutor bool
		auth         func(*logsEnv) string
		msg          *v1alpha1.RunLogsRequest
		want         connect.Code
	}{
		{"no executor", false, func(e *logsEnv) string { return e.acme },
			&v1alpha1.RunLogsRequest{Name: "run-1"}, connect.CodeUnimplemented},
		{"since", true, func(e *logsEnv) string { return e.acme },
			&v1alpha1.RunLogsRequest{Name: "run-1", Since: timestamppb.Now()}, connect.CodeInvalidArgument},
		{"unknown run", true, func(e *logsEnv) string { return e.acme },
			&v1alpha1.RunLogsRequest{Name: "nope"}, connect.CodeNotFound},
		{"bad name", true, func(e *logsEnv) string { return e.acme },
			&v1alpha1.RunLogsRequest{Name: "../x"}, connect.CodeInvalidArgument},
		{"another colony", true, func(e *logsEnv) string { return e.acme },
			&v1alpha1.RunLogsRequest{Colony: "other", Name: "run-1"}, connect.CodePermissionDenied},
		{"run token", true, func(e *logsEnv) string { return e.runTok },
			&v1alpha1.RunLogsRequest{Colony: "acme", Name: "run-1"}, connect.CodePermissionDenied},
		{"no token", true, func(*logsEnv) string { return "" },
			&v1alpha1.RunLogsRequest{Colony: "acme", Name: "run-1"}, connect.CodeUnauthenticated},
		{"hive operator without colony", true, func(e *logsEnv) string { return e.hive },
			&v1alpha1.RunLogsRequest{Name: "run-1"}, connect.CodeInvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLogsEnv(t, tc.withExecutor)
			_, err := e.read(context.Background(), tc.auth(e), tc.msg)
			if connect.CodeOf(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestLogsHiveOperatorReadsAnyColony(t *testing.T) {
	e := newLogsEnv(t, true)
	e.cell(t, "other", "run-1", "", 1, "hello\n")
	got, err := e.read(context.Background(), e.hive, &v1alpha1.RunLogsRequest{Colony: "other", Name: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1:", "1:hello\n"}; !slices.Equal(got, want) {
		t.Fatalf("chunks = %q, want %q", got, want)
	}
}
