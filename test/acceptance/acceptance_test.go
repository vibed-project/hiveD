//go:build acceptance

// Package acceptance is hiveD's acceptance test: M1's, and M2's Policy and
// approval scenarios in policy_test.go. It drives a running
// stack: a Keeper with the local-docker Executor, the Drone image, mindD, the
// fake model following testdata/fake-script.json, and examples/hello-agent's
// MCP server. scripts/acceptance.sh starts that stack and runs this test
// against it; `make test-acceptance` calls the script.
//
// The test talks to the Keeper's API, applies manifests with the hived CLI as
// a user would, and uses the container engine to kill Cells and to restart
// the Keeper.
package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

const colony = "accept"

// env is the stack under test.
type env struct {
	server, token, cli, engine, keeper string
	runs                               v1alpha1connect.RunServiceClient
	events                             v1alpha1connect.EventServiceClient
	approvals                          v1alpha1connect.ApprovalServiceClient
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{
		server: getenv("HIVED_ACCEPTANCE_SERVER", "http://127.0.0.1:8080"),
		token:  os.Getenv("HIVED_ACCEPTANCE_TOKEN"),
		cli:    getenv("HIVED_ACCEPTANCE_CLI", "../../bin/hived"),
		engine: getenv("HIVED_CONTAINER_ENGINE", "docker"),
		keeper: getenv("HIVED_ACCEPTANCE_KEEPER", "hived-keeper"),
	}
	if e.token == "" {
		t.Skip("HIVED_ACCEPTANCE_TOKEN is not set: run scripts/acceptance.sh")
	}
	auth := connect.WithInterceptors(bearer(e.token))
	e.runs = v1alpha1connect.NewRunServiceClient(http.DefaultClient, e.server, auth)
	e.events = v1alpha1connect.NewEventServiceClient(http.DefaultClient, e.server, auth)
	e.approvals = v1alpha1connect.NewApprovalServiceClient(http.DefaultClient, e.server, auth)
	return e
}

func getenv(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

type bearer string

func (b bearer) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+string(b))
		return next(ctx, req)
	}
}

func (b bearer) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+string(b))
		return conn
	}
}

func (b bearer) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// hived runs the CLI against the stack.
func (e *env) hived(t *testing.T, args ...string) string {
	t.Helper()
	args = append([]string{"--server", e.server, "--token", e.token}, args...)
	out, err := exec.Command(e.cli, args...).CombinedOutput() //nolint:gosec // the test's own CLI
	if err != nil {
		t.Fatalf("hived %s: %v\n%s", strings.Join(args[4:], " "), err, out)
	}
	return string(out)
}

func (e *env) engineCmd(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command(e.engine, args...).CombinedOutput(); err != nil { //nolint:gosec // the test's own engine
		t.Fatalf("%s %s: %v\n%s", e.engine, strings.Join(args, " "), err, out)
	}
}

// name returns a Run name that no earlier pass used.
func name(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

func (e *env) start(t *testing.T, col, agent, run string) {
	t.Helper()
	e.hived(t, "--colony", col, "run", agent, "--name", run, "--input", `{"name":"colony"}`)
}

func (e *env) get(t *testing.T, col, run string) *v1alpha1.Run {
	t.Helper()
	var last error
	// The Keeper may be restarting.
	for range 60 {
		res, err := e.runs.Get(context.Background(), connect.NewRequest(&v1alpha1.GetRunRequest{Colony: col, Name: run}))
		if err == nil {
			return res.Msg
		}
		last = err
		time.Sleep(time.Second)
	}
	t.Fatalf("get run %s: %v", run, last)
	return nil
}

// await polls the Run until done says so or the timeout passes.
func (e *env) await(t *testing.T, col, run string, timeout time.Duration, what string, done func(*v1alpha1.RunStatus) bool) *v1alpha1.RunStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s := e.get(t, col, run).GetStatus()
		if done(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: waited %s for %s; status %v", run, timeout, what, s)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func terminal(s *v1alpha1.RunStatus) bool {
	switch s.GetPhase() {
	case v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED, v1alpha1.RunPhase_RUN_PHASE_FAILED,
		v1alpha1.RunPhase_RUN_PHASE_CANCELLED, v1alpha1.RunPhase_RUN_PHASE_TIMED_OUT:
		return true
	}
	return false
}

func (e *env) finish(t *testing.T, col, run string) *v1alpha1.RunStatus {
	t.Helper()
	return e.await(t, col, run, 3*time.Minute, "the end", terminal)
}

func expectSucceeded(t *testing.T, s *v1alpha1.RunStatus, output string) {
	t.Helper()
	if s.GetPhase() != v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED {
		t.Fatalf("phase %s (%q), want SUCCEEDED", s.GetPhase(), s.GetMessage())
	}
	if got := s.GetResult().GetFields()["output"].GetStringValue(); got != output {
		t.Fatalf("output %q, want %q", got, output)
	}
}

type event struct {
	Type    string
	Payload map[string]any
}

func (e *env) eventsOf(t *testing.T, col, run string) []event {
	t.Helper()
	res, err := e.events.List(context.Background(), connect.NewRequest(&v1alpha1.ListEventsRequest{Colony: col, Run: run, Limit: 1000}))
	if err != nil {
		t.Fatalf("events of %s: %v", run, err)
	}
	var out []event
	for _, ev := range res.Msg.GetItems() {
		out = append(out, event{Type: ev.GetType(), Payload: ev.GetPayload().AsMap()})
	}
	return out
}

func count(evs []event, kind string) int {
	n := 0
	for _, ev := range evs {
		if ev.Type == kind {
			n++
		}
	}
	return n
}

// logs reads every attempt's Cell output, keyed by attempt.
func (e *env) logs(t *testing.T, col, run string) map[int32]string {
	t.Helper()
	stream, err := e.runs.Logs(context.Background(), connect.NewRequest(&v1alpha1.RunLogsRequest{Colony: col, Name: run}))
	if err != nil {
		t.Fatalf("logs of %s: %v", run, err)
	}
	defer func() { _ = stream.Close() }()
	out := map[int32]string{}
	for stream.Receive() {
		out[stream.Msg().GetAttempt()] += string(stream.Msg().GetData())
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("logs of %s: %v", run, err)
	}
	return out
}

// kill kills the Cell of the Run's current attempt. It returns that attempt
// and the steps it had reported done.
func (e *env) kill(t *testing.T, col, run string) (int32, int64) {
	t.Helper()
	s := e.await(t, col, run, time.Minute, "a running Cell", func(s *v1alpha1.RunStatus) bool {
		return s.GetPhase() == v1alpha1.RunPhase_RUN_PHASE_RUNNING && s.GetCellRef() != ""
	})
	e.engineCmd(t, "kill", s.GetCellRef())
	t.Logf("%s: killed the Cell of attempt %d after step %d", run, s.GetAttempt(), s.GetSteps())
	return s.GetAttempt(), s.GetSteps()
}

func TestApplyManifests(t *testing.T) {
	e := setup(t)
	e.hived(t, "apply", "-f", "testdata/agents.yaml")
	e.hived(t, "apply", "-f", "testdata/policy.yaml")
	e.hived(t, "apply", "-f", "../../examples/hello-agent/hello.yaml")
	e.hived(t, "apply", "-f", "../../examples/hello-agent/version-fake.yaml")
}

// TestHelloAgent runs examples/hello-agent: one call to a real MCP server
// through the Tool Broker, and the greeting as the answer.
func TestHelloAgent(t *testing.T) {
	e := setup(t)
	run := name("hello")
	e.start(t, "demo", "hello", run)
	s := e.finish(t, "demo", run)
	expectSucceeded(t, s, "Hello, colony!")

	evs := e.eventsOf(t, "demo", run)
	if count(evs, "ToolCalled") != 1 {
		t.Fatalf("events %v, want one ToolCalled", evs)
	}
	if logs := e.logs(t, "demo", run); !strings.Contains(logs[1], "the Run finished") {
		t.Fatalf("logs %q", logs)
	}
}

// TestKillTheCellMidRun is M1's definition of done: kill the Cell mid-run
// and the Run resumes from its last checkpoint in a new Cell. The kills land
// at different points of the Run: during the first model reply, after some
// steps, and twice in one Run.
func TestKillTheCellMidRun(t *testing.T) {
	e := setup(t)
	cases := []struct {
		name string
		// atSteps lists, per kill, how many steps must be done first.
		atSteps []int64
		// pause is how long to wait after that before killing, to land
		// inside a model reply or a tool call.
		pause time.Duration
	}{
		{"during the first reply", []int64{0}, 500 * time.Millisecond},
		{"during a tool call", []int64{1}, 1500 * time.Millisecond},
		{"between steps", []int64{2}, 0},
		{"twice", []int64{1, 3}, 1200 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := name("slow")
			e.start(t, colony, "slow", run)
			var done []int64 // steps reported done when each Cell was killed
			for i, steps := range tc.atSteps {
				e.await(t, colony, run, 2*time.Minute, fmt.Sprintf("step %d of attempt %d", steps, i+1), func(s *v1alpha1.RunStatus) bool {
					return s.GetAttempt() == int32(i+1) && s.GetPhase() == v1alpha1.RunPhase_RUN_PHASE_RUNNING && s.GetSteps() >= steps
				})
				time.Sleep(tc.pause)
				attempt, steps := e.kill(t, colony, run)
				if attempt != int32(i+1) {
					t.Fatalf("killed attempt %d, want %d", attempt, i+1)
				}
				done = append(done, steps)
			}

			s := e.finish(t, colony, run)
			expectSucceeded(t, s, "slept four times")
			kills := int32(len(tc.atSteps))
			if s.GetAttempt() != kills+1 {
				t.Fatalf("finished in attempt %d, want %d", s.GetAttempt(), kills+1)
			}
			evs := e.eventsOf(t, colony, run)
			if n := count(evs, "CellLost"); n != int(kills) {
				t.Fatalf("%d CellLost events, want %d", n, kills)
			}
			checkToolCalls(t, evs)
			checkResumed(t, e.logs(t, colony, run), done)
		})
	}
}

// checkToolCalls checks that every sleep ran exactly once, and that a new
// attempt did not start again from the first step.
func checkToolCalls(t *testing.T, evs []event) {
	t.Helper()
	ran := map[string]int{}
	firstStep := map[int64]int64{} // attempt -> first step it called a tool in
	for _, ev := range evs {
		if ev.Type != "ToolCalled" {
			continue
		}
		p := ev.Payload
		attempt, step := int64(p["attempt"].(float64)), int64(p["step"].(float64))
		if _, seen := firstStep[attempt]; !seen {
			firstStep[attempt] = step
		}
		if p["replayed"] == false && p["outcome"] == "completed" {
			ran[p["call_id"].(string)]++
		}
	}
	if len(ran) != 4 {
		t.Fatalf("%d distinct sleeps ran (%v), want 4", len(ran), ran)
	}
	for id, n := range ran {
		if n != 1 {
			t.Fatalf("call %s ran %d times", id, n)
		}
	}
	// Steps are counted from 1. An attempt after the first that had done any
	// work picks up where it stopped.
	attempts := slices.Sorted(func(yield func(int64) bool) {
		for a := range firstStep {
			if !yield(a) {
				return
			}
		}
	})
	for i := 1; i < len(attempts); i++ {
		if firstStep[attempts[i]] < firstStep[attempts[i-1]] {
			t.Fatalf("attempt %d started at step %d, before attempt %d (%v)", attempts[i], firstStep[attempts[i]], attempts[i-1], firstStep)
		}
	}
}

var resumedAt = regexp.MustCompile(`"msg":"resuming from a checkpoint"[^\n]*"steps":(\d+)`)

// checkResumed checks, in the Drones' own logs, that every attempt after one
// that had finished steps resumed from a checkpoint holding at least those
// steps. A Cell killed before its first step has no checkpoint, and the next
// attempt rightly starts from the beginning.
func checkResumed(t *testing.T, logs map[int32]string, done []int64) {
	t.Helper()
	for i, steps := range done {
		attempt := int32(i + 2)
		m := resumedAt.FindStringSubmatch(logs[attempt])
		switch {
		case m == nil && steps > 0:
			t.Fatalf("attempt %d did not resume from a checkpoint; its log:\n%s", attempt, logs[attempt])
		case m != nil:
			if got, _ := strconv.ParseInt(m[1], 10, 64); got < steps {
				t.Fatalf("attempt %d resumed at step %d, but %d were done", attempt, got, steps)
			}
		}
	}
	last := int32(len(done) + 1)
	if !strings.Contains(logs[last], "the Run finished") {
		t.Fatalf("the last attempt did not finish the Run; its log:\n%s", logs[last])
	}
}

// TestKeeperRestart restarts the Keeper while a Run is in the middle of its
// steps. The Run finishes, in the Cell it had or in a new one.
func TestKeeperRestart(t *testing.T) {
	e := setup(t)
	run := name("restart")
	e.start(t, colony, "slow", run)
	e.await(t, colony, run, 2*time.Minute, "step 1", func(s *v1alpha1.RunStatus) bool { return s.GetSteps() >= 1 })
	e.engineCmd(t, "restart", e.keeper)
	t.Logf("%s: restarted the Keeper", run)

	s := e.finish(t, colony, run)
	expectSucceeded(t, s, "slept four times")
	checkToolCalls(t, e.eventsOf(t, colony, run))
}

// TestCancel cancels a Run mid-run: the Drone exits and the Run ends
// CANCELLED without another attempt.
func TestCancel(t *testing.T) {
	e := setup(t)
	run := name("cancel")
	e.start(t, colony, "slow", run)
	e.await(t, colony, run, 2*time.Minute, "step 1", func(s *v1alpha1.RunStatus) bool { return s.GetSteps() >= 1 })

	r := e.get(t, colony, run)
	r.Spec.Cancel = true
	if _, err := e.runs.Apply(context.Background(), connect.NewRequest(&v1alpha1.ApplyRunRequest{Object: r})); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	s := e.finish(t, colony, run)
	if s.GetPhase() != v1alpha1.RunPhase_RUN_PHASE_CANCELLED || s.GetAttempt() != 1 {
		t.Fatalf("phase %s attempt %d (%q), want CANCELLED in attempt 1", s.GetPhase(), s.GetAttempt(), s.GetMessage())
	}
	if !strings.Contains(e.logs(t, colony, run)[1], "the Run was cancelled") {
		t.Fatal("the Drone did not say it was cancelled")
	}
}

// TestTimeout runs an Agent whose time limit is shorter than its work. The
// Drone and the Keeper both enforce the limit (ADR-0008): the Drone ends the
// Run FAILED, the Keeper TIMED_OUT, whichever gets there first.
func TestTimeout(t *testing.T) {
	e := setup(t)
	run := name("timeout")
	e.start(t, colony, "slow-limited", run)
	s := e.finish(t, colony, run)
	switch {
	case s.GetPhase() == v1alpha1.RunPhase_RUN_PHASE_TIMED_OUT:
		if n := count(e.eventsOf(t, colony, run), "RunTimedOut"); n != 1 {
			t.Fatalf("%d RunTimedOut events", n)
		}
	case s.GetPhase() == v1alpha1.RunPhase_RUN_PHASE_FAILED && strings.Contains(s.GetMessage(), "time limit"):
	default:
		t.Fatalf("phase %s (%q), want the time limit to end it", s.GetPhase(), s.GetMessage())
	}
	if s.GetSteps() >= 5 {
		t.Fatalf("the Run did all %d steps", s.GetSteps())
	}
}

// TestSpawnAndWait runs a parent that starts a child Run through an AGENT
// Tool, waits for it with wait_run, and answers with the child's output.
func TestSpawnAndWait(t *testing.T) {
	e := setup(t)
	run := name("parent")
	e.start(t, colony, "parent", run)
	s := e.finish(t, colony, run)
	expectSucceeded(t, s, "the child said: child done")

	res, err := e.runs.List(context.Background(), connect.NewRequest(&v1alpha1.ListRunsRequest{
		Options: &v1alpha1.ListOptions{Colony: colony, LabelSelector: map[string]string{"hived.io/parent-run": run}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	children := res.Msg.GetItems()
	if len(children) != 1 {
		t.Fatalf("%d children, want 1", len(children))
	}
	child := children[0]
	if child.GetSpec().GetParentRunRef() != run || child.GetStatus().GetPhase() != v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED {
		t.Fatalf("child %s: parent %q phase %s", child.GetMetadata().GetName(), child.GetSpec().GetParentRunRef(), child.GetStatus().GetPhase())
	}
	input, _ := json.Marshal(child.GetSpec().GetInput().AsMap())
	if !bytes.Contains(input, []byte(`"task":"answer"`)) {
		t.Fatalf("child input %s", input)
	}
}

// TestAToolGetsARunToken is #72's: the Broker sends the Tool "whoami" a Run
// token for its own audience, which the server verifies with the Keeper's
// published keys; the same server through a Tool without a credential gets
// none. The Cell holds neither.
func TestAToolGetsARunToken(t *testing.T) {
	e := setup(t)
	run := name("whoami")
	e.start(t, "accept", "whoami", run)
	expectSucceeded(t, e.finish(t, "accept", run), "true accept "+run)

	anon := name("anonymous")
	e.start(t, "accept", "anonymous", anon)
	expectSucceeded(t, e.finish(t, "accept", anon), "false no credential")
}
