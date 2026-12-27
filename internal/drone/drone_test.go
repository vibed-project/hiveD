package drone_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/drone"
)

// crash simulates the Cell dying at the n-th persisted effect: a write to
// memory, or a tool call that has run and whose answer is lost. It panics, as
// a process that is killed does not return.
type crash struct {
	mu     sync.Mutex
	at     int // 0: never
	count  int
	killed bool
}

type died struct{ at int }

func (c *crash) hit() {
	c.mu.Lock()
	c.count++
	boom := c.at != 0 && c.count == c.at
	if boom {
		c.killed = true
	}
	n := c.count
	c.mu.Unlock()
	if boom {
		panic(died{n})
	}
}

func (c *crash) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

// memFake is persistent memory. Writes count as crash points: the write
// happens, then the Cell may die before it knows.
type memFake struct {
	mu      sync.Mutex
	crash   *crash
	cp      *drone.Checkpoint
	version int
	events  map[string]drone.Event
	order   []string
}

func newMem(c *crash) *memFake { return &memFake{crash: c, events: map[string]drone.Event{}} }

func (m *memFake) Load(context.Context) (*drone.Checkpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cp == nil {
		return nil, nil
	}
	c := *m.cp
	c.Messages = slices.Clone(m.cp.Messages)
	return &c, nil
}

func (m *memFake) Save(_ context.Context, c drone.Checkpoint) (string, error) {
	m.mu.Lock()
	c.Messages = slices.Clone(c.Messages)
	m.cp = &c
	m.version++
	ref := fmt.Sprintf("cp@%d", m.version)
	m.mu.Unlock()
	m.crash.hit()
	return ref, nil
}

func (m *memFake) Append(_ context.Context, e drone.Event) error {
	m.mu.Lock()
	if old, ok := m.events[e.DedupKey]; ok {
		same := string(old.Payload) == string(e.Payload)
		m.mu.Unlock()
		if !same {
			return errors.New("different event under the key")
		}
		return nil
	}
	m.events[e.DedupKey] = e
	m.order = append(m.order, e.DedupKey)
	m.mu.Unlock()
	m.crash.hit()
	return nil
}

// toolFake is a Tool Broker that, like the real one, runs a call at most once
// per (step, call id) and answers a repeat from its record.
type toolFake struct {
	mu      sync.Mutex
	crash   *crash
	records map[string]string // "step/id" -> content
	runs    map[string]int    // tool name -> executions
	waits   int               // wait calls that answered "not done"
	// err, if set, is returned for the next calls instead of running them.
	err   func(name string) error
	tools []*v1alpha1.ToolDescriptor
	// held is how many times a call is answered as pending, as a call held
	// for an Approval is, before it runs; asks counts them per call.
	held int
	asks map[string]int
}

func newTools(c *crash) *toolFake {
	t := &toolFake{crash: c, records: map[string]string{}, runs: map[string]int{}}
	obj, _ := structpb.NewStruct(map[string]any{"type": "object"})
	t.tools = []*v1alpha1.ToolDescriptor{
		{Name: "echo", Description: "Echoes.", InputSchema: obj},
		{Name: "wait", Description: "Waits.", InputSchema: obj, Repeatable: true},
	}
	return t
}

func (t *toolFake) ListRunTools(context.Context, *connect.Request[v1alpha1.ListRunToolsRequest]) (*connect.Response[v1alpha1.ListRunToolsResponse], error) {
	return connect.NewResponse(&v1alpha1.ListRunToolsResponse{Tools: t.tools}), nil
}

func (t *toolFake) CallTool(_ context.Context, req *connect.Request[v1alpha1.CallToolRequest]) (*connect.Response[v1alpha1.CallToolResponse], error) {
	m := req.Msg
	t.mu.Lock()
	if t.err != nil {
		if err := t.err(m.GetName()); err != nil {
			t.mu.Unlock()
			return nil, err
		}
	}
	key := fmt.Sprintf("%d/%s", m.GetStep(), m.GetCallId())
	if _, done := t.records[key]; !done && t.asks[key] < t.held {
		if t.asks == nil {
			t.asks = map[string]int{}
		}
		t.asks[key]++
		t.mu.Unlock()
		s, _ := structpb.NewStruct(map[string]any{"done": false, "status": "waiting_for_approval"})
		return connect.NewResponse(&v1alpha1.CallToolResponse{Content: s, Pending: true}), nil
	}
	content, seen := t.records[key]
	if !seen {
		t.runs[m.GetName()]++
		switch m.GetName() {
		case "wait":
			// The child is done after two answers that it is not.
			t.waits++
			done := t.waits > 2
			content = fmt.Sprintf(`{"run":"kid","phase":"x","done":%v}`, done)
		default:
			b, _ := json.Marshal(map[string]any{"echoed": m.GetArguments().AsMap()})
			content = string(b)
		}
		t.records[key] = content
	}
	t.mu.Unlock()
	if !seen {
		t.crash.hit() // the work is done; the answer may be lost
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(content), &out)
	s, _ := structpb.NewStruct(out)
	return connect.NewResponse(&v1alpha1.CallToolResponse{Content: s, Replayed: seen}), nil
}

// modelFake answers from a script, by how many replies the transcript holds.
type modelFake struct {
	mu     sync.Mutex
	script []drone.Reply
	asked  []int // for each call, the number of replies already in the transcript
	err    func(n int) error
}

func (m *modelFake) Complete(_ context.Context, msgs []drone.Message, _ []drone.ToolSpec) (drone.Reply, error) {
	n := 0
	for _, x := range msgs {
		if x.Role == "assistant" {
			n++
		}
	}
	m.mu.Lock()
	m.asked = append(m.asked, n)
	call := len(m.asked)
	fail := m.err
	m.mu.Unlock()
	if fail != nil {
		if err := fail(call); err != nil {
			return drone.Reply{}, err
		}
	}
	if n >= len(m.script) {
		return drone.Reply{Content: "done"}, nil
	}
	return m.script[n], nil
}

func toolCall(id, name, args string) drone.ToolCall {
	return drone.ToolCall{ID: id, Type: "function", Function: drone.FunctionCall{Name: name, Arguments: args}}
}

// keeperFake is the Keeper's DroneService.
type keeperFake struct {
	mu        sync.Mutex
	manifest  *v1alpha1.RunManifest
	signals   []v1alpha1.ControlSignal
	beatErr   error
	finishErr func(n int) error
	finishes  []*v1alpha1.FinishRequest
	beats     int
	resume    bool
	identity  string
}

func (k *keeperFake) Bootstrap(context.Context, *connect.Request[v1alpha1.BootstrapRequest]) (*connect.Response[v1alpha1.BootstrapResponse], error) {
	return connect.NewResponse(&v1alpha1.BootstrapResponse{Manifest: k.manifest, IdentityToken: k.token(), MemoryToken: "mem", Resume: k.resume}), nil
}

func (k *keeperFake) token() string {
	if k.identity != "" {
		return k.identity
	}
	return "id"
}

func (k *keeperFake) Heartbeat(context.Context, *connect.Request[v1alpha1.HeartbeatRequest]) (*connect.Response[v1alpha1.HeartbeatResponse], error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.beats++
	if k.beatErr != nil {
		return nil, k.beatErr
	}
	out := &v1alpha1.HeartbeatResponse{Signals: k.signals}
	return connect.NewResponse(out), nil
}

func (k *keeperFake) Finish(_ context.Context, req *connect.Request[v1alpha1.FinishRequest]) (*connect.Response[v1alpha1.FinishResponse], error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.finishErr != nil {
		if err := k.finishErr(len(k.finishes) + 1); err != nil {
			k.finishes = append(k.finishes, nil)
			return nil, err
		}
	}
	k.finishes = append(k.finishes, req.Msg)
	return connect.NewResponse(&v1alpha1.FinishResponse{}), nil
}

func (k *keeperFake) finished() []*v1alpha1.FinishRequest {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []*v1alpha1.FinishRequest
	for _, f := range k.finishes {
		if f != nil {
			out = append(out, f)
		}
	}
	return out
}

func newKeeper() *keeperFake {
	in, _ := structpb.NewStruct(map[string]any{"prompt": "Do the thing."})
	return &keeperFake{manifest: &v1alpha1.RunManifest{
		Run: &v1alpha1.Run{
			Metadata: &v1alpha1.ObjectMeta{Name: "r1", Colony: "acme"},
			Spec:     &v1alpha1.RunSpec{AgentRef: "bot", Input: in},
		},
		AgentVersion: &v1alpha1.AgentVersion{Spec: &v1alpha1.AgentVersionSpec{
			Instructions: "Be brief.", Model: &v1alpha1.ModelSpec{Name: "small"},
		}},
		ToolBrokerUrl: "http://keeper",
		Memory:        &v1alpha1.MemoryConfig{KeyPrefix: "run/uid-1/"},
	}}
}

type rig struct {
	keeper *keeperFake
	tools  *toolFake
	model  *modelFake
	mem    *memFake
	crash  *crash
}

func newRig() *rig {
	c := &crash{}
	return &rig{keeper: newKeeper(), tools: newTools(c), mem: newMem(c), crash: c, model: &modelFake{script: []drone.Reply{
		{Content: "Let me look.", ToolCalls: []drone.ToolCall{toolCall("a", "echo", `{"n":1}`), toolCall("b", "echo", `{"n":2}`)}},
		{ToolCalls: []drone.ToolCall{toolCall("c", "wait", `{"run":"kid"}`)}},
		{Content: "All done."},
	}}}
}

func (r *rig) drone(attempt int32, mutate ...func(*drone.Config)) *drone.Drone {
	cfg := drone.Config{
		Colony: "acme", Run: "r1", Attempt: attempt,
		Keeper: r.keeper, Tokens: drone.NewTokens("boot"),
		Broker:            func(string) v1alpha1connect.ToolBrokerServiceClient { return r.tools },
		Model:             func(*v1alpha1.RunManifest) drone.Model { return r.model },
		Memory:            func(*v1alpha1.RunManifest) (drone.Memory, error) { return r.mem, nil },
		HeartbeatInterval: time.Hour, // steps send their own
		Backoff:           drone.Backoff{Min: time.Millisecond, Max: 5 * time.Millisecond},
		Log:               slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, m := range mutate {
		m(&cfg)
	}
	return drone.New(cfg)
}

// run runs a Drone to its end, or to the crash. It returns whether the Cell died.
func (r *rig) run(t *testing.T, attempt int32, mutate ...func(*drone.Config)) (out drone.Outcome, err error, died_ bool) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(died); !ok {
				panic(p)
			}
			died_ = true
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err = r.drone(attempt, mutate...).Run(ctx)
	return out, err, false
}

func TestARunThatNeedsToolsFinishes(t *testing.T) {
	r := newRig()
	out, err, died := r.run(t, 1)
	if err != nil || died || out != drone.Finished {
		t.Fatalf("outcome %v, err %v, died %v", out, err, died)
	}
	fin := r.keeper.finished()
	if len(fin) != 1 || fin[0].Phase != v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED ||
		fin[0].Result.AsMap()["output"] != "All done." || fin[0].Step != 3 {
		t.Fatalf("finish = %v", fin)
	}
	if r.tools.runs["echo"] != 2 || r.tools.runs["wait"] != 3 {
		t.Fatalf("executions = %v, want echo 2 and wait 3 (two answers of not done, then done)", r.tools.runs)
	}
	cp, _ := r.mem.Load(context.Background())
	roles := make([]string, 0, len(cp.Messages))
	for _, m := range cp.Messages {
		roles = append(roles, m.Role)
	}
	want := "system user assistant tool tool assistant tool assistant"
	if strings.Join(roles, " ") != want {
		t.Fatalf("transcript roles = %v, want %s", roles, want)
	}
	if cp.Messages[1].Content != "Do the thing." {
		t.Fatalf("the input is %q", cp.Messages[1].Content)
	}
}

// The Cell may die at any persisted effect. The next attempt carries on from
// the checkpoint, and the end is the same as if nothing had happened: the same
// transcript, the same episodic log, and no tool run twice.
func TestACrashAtAnyPointResumesToTheSameEnd(t *testing.T) {
	base := newRig()
	if out, err, died := base.run(t, 1); err != nil || died || out != drone.Finished {
		t.Fatalf("baseline: %v %v %v", out, err, died)
	}
	baseCP, _ := base.mem.Load(context.Background())
	points := base.crash.total()
	if points < 8 {
		t.Fatalf("only %d crash points; the test is not exercising the loop", points)
	}

	for at := 1; at <= points; at++ {
		r := newRig()
		r.crash.at = at
		if _, _, died := r.run(t, 1); !died {
			t.Fatalf("crash point %d: the Cell did not die", at)
		}
		r.crash.at = 0
		out, err, died := r.run(t, 2)
		if err != nil || died || out != drone.Finished {
			t.Fatalf("crash point %d: the next attempt: %v %v %v", at, out, err, died)
		}
		cp, _ := r.mem.Load(context.Background())
		if !slices.Equal(jsonOf(cp.Messages), jsonOf(baseCP.Messages)) {
			t.Fatalf("crash point %d: the transcript differs\n got %s\nwant %s", at, jsonOf(cp.Messages), jsonOf(baseCP.Messages))
		}
		if !slices.Equal(r.mem.order, base.mem.order) && !sameSet(r.mem.order, base.mem.order) {
			t.Fatalf("crash point %d: the episodic log differs\n got %v\nwant %v", at, r.mem.order, base.mem.order)
		}
		for name, n := range base.tools.runs {
			if name == "wait" {
				continue // the wait answers depend on how many were asked
			}
			if r.tools.runs[name] != n {
				t.Fatalf("crash point %d: tool %s ran %d times, want %d", at, name, r.tools.runs[name], n)
			}
		}
		// A reply that was saved is never asked for again.
		seen := map[int]int{}
		for _, n := range r.model.asked {
			seen[n]++
		}
		for n := range 3 {
			if seen[n] != 1 {
				t.Fatalf("crash point %d: the reply after %d earlier replies was asked for %d times, want 1", at, n, seen[n])
			}
		}
		fin := r.keeper.finished()
		if len(fin) != 1 || fin[0].Phase != v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED {
			t.Fatalf("crash point %d: finish = %v", at, fin)
		}
	}
}

func jsonOf(msgs []drone.Message) []string {
	var out []string
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		out = append(out, string(b))
	}
	return out
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

func TestAReplySavedBeforeItsToolsRunIsNotAskedForAgain(t *testing.T) {
	r := newRig()
	// Die in the first tool call: the reply is saved, the tool has run.
	r.tools.crash = &crash{at: 1}
	if _, _, died := r.run(t, 1); !died {
		t.Fatal("the Cell did not die")
	}
	r.tools.crash = &crash{}
	before := len(r.model.asked)
	if out, err, _ := r.run(t, 2); err != nil || out != drone.Finished {
		t.Fatalf("%v %v", out, err)
	}
	for _, n := range r.model.asked[before:] {
		if n == 0 {
			t.Fatal("the first reply was asked for again after it was saved")
		}
	}
	if r.tools.runs["echo"] != 2 {
		t.Fatalf("echo ran %d times, want 2", r.tools.runs["echo"])
	}
}

func TestACancelStopsTheDroneWithoutFinish(t *testing.T) {
	r := newRig()
	r.keeper.signals = []v1alpha1.ControlSignal{v1alpha1.ControlSignal_CONTROL_SIGNAL_CANCEL}
	hold := make(chan struct{})
	r.model.err = func(int) error { <-hold; return nil }
	go func() {
		time.Sleep(20 * time.Millisecond)
		// the heartbeat that carries the signal
		close(hold)
	}()
	out, err, died := r.run(t, 1, func(c *drone.Config) { c.HeartbeatInterval = 5 * time.Millisecond })
	if err != nil || died || out != drone.Cancelled {
		t.Fatalf("outcome %v, err %v", out, err)
	}
	if n := len(r.keeper.finished()); n != 0 {
		t.Fatalf("a cancelled Drone called Finish %d times", n)
	}
}

func TestAStaleDroneStopsWithoutFinish(t *testing.T) {
	r := newRig()
	r.keeper.beatErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("not the current attempt"))
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Replaced {
		t.Fatalf("outcome %v, err %v", out, err)
	}
	if n := len(r.keeper.finished()); n != 0 {
		t.Fatalf("a stale Drone called Finish %d times", n)
	}
}

func TestAFinishThatIsRefusedAsStaleEndsWithoutError(t *testing.T) {
	r := newRig()
	r.keeper.finishErr = func(int) error { return connect.NewError(connect.CodeFailedPrecondition, errors.New("over")) }
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Replaced {
		t.Fatalf("outcome %v, err %v", out, err)
	}
}

func TestAKeeperThatIsAwayIsAskedAgain(t *testing.T) {
	r := newRig()
	r.keeper.finishErr = func(n int) error {
		if n <= 3 {
			return connect.NewError(connect.CodeUnavailable, errors.New("away"))
		}
		return nil
	}
	calls := 0
	r.tools.err = func(string) error {
		calls++
		if calls <= 3 {
			return connect.NewError(connect.CodeUnavailable, errors.New("away"))
		}
		return nil
	}
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Finished || len(r.keeper.finished()) != 1 {
		t.Fatalf("outcome %v, err %v, finishes %v", out, err, r.keeper.finished())
	}
	if r.tools.runs["echo"] != 2 {
		t.Fatalf("echo ran %d times, want 2 even though calls were repeated", r.tools.runs["echo"])
	}
}

func TestTheModelGatewayCodesAreActedOn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome drone.Outcome
		phase   v1alpha1.RunPhase
		model   int // how many times the model was asked
	}{
		{"budget used up", &drone.ModelError{Status: 403, Code: "run_token_budget_exhausted"}, drone.Finished, v1alpha1.RunPhase_RUN_PHASE_FAILED, 1},
		{"model not allowed", &drone.ModelError{Status: 403, Code: "model_not_allowed"}, drone.Finished, v1alpha1.RunPhase_RUN_PHASE_FAILED, 1},
		{"another call is running, then it is not", nil, drone.Finished, v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig()
			r.model.script = []drone.Reply{{Content: "fine"}}
			if tc.err != nil {
				r.model.err = func(int) error { return tc.err }
			} else {
				r.model.err = func(n int) error {
					if n <= 3 {
						return &drone.ModelError{Status: 429, Code: "call_in_progress"}
					}
					return nil
				}
			}
			out, err, _ := r.run(t, 1)
			fin := r.keeper.finished()
			if err != nil || out != tc.outcome || len(fin) != 1 || fin[0].Phase != tc.phase {
				t.Fatalf("outcome %v, err %v, finish %v", out, err, fin)
			}
			if tc.model != 0 && len(r.model.asked) != tc.model {
				t.Fatalf("the model was asked %d times, want %d: a refusal is not retried", len(r.model.asked), tc.model)
			}
		})
	}
}

func TestAGatewayThatSaysTheAttemptEndedStopsTheDrone(t *testing.T) {
	r := newRig()
	r.model.err = func(int) error { return &drone.ModelError{Status: 403, Code: "attempt_not_current"} }
	r.keeper.beatErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("stale"))
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Replaced || len(r.keeper.finished()) != 0 {
		t.Fatalf("outcome %v, err %v, finishes %d", out, err, len(r.keeper.finished()))
	}
}

func TestAnUnreachableGatewayIsRetriedUntilItAnswers(t *testing.T) {
	r := newRig()
	r.model.script = []drone.Reply{{Content: "fine"}}
	r.model.err = func(n int) error {
		if n <= 8 {
			return errTransport
		}
		return nil
	}
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Finished {
		t.Fatalf("outcome %v, err %v", out, err)
	}
}

func TestTheStepLimitFailsTheRun(t *testing.T) {
	r := newRig()
	r.keeper.manifest.AgentVersion.Spec.Limits = &v1alpha1.LimitsSpec{MaxSteps: 2}
	r.model.script = []drone.Reply{
		{ToolCalls: []drone.ToolCall{toolCall("a", "echo", `{}`)}},
		{ToolCalls: []drone.ToolCall{toolCall("b", "echo", `{}`)}},
		{ToolCalls: []drone.ToolCall{toolCall("c", "echo", `{}`)}},
	}
	out, err, _ := r.run(t, 1)
	fin := r.keeper.finished()
	if err != nil || out != drone.Finished || len(fin) != 1 || fin[0].Phase != v1alpha1.RunPhase_RUN_PHASE_FAILED ||
		!strings.Contains(fin[0].Message, "2 steps") {
		t.Fatalf("outcome %v, err %v, finish %v", out, err, fin)
	}
	if r.tools.runs["echo"] != 2 {
		t.Fatalf("echo ran %d times, want 2", r.tools.runs["echo"])
	}
}

func TestTheTimeLimitFailsTheRun(t *testing.T) {
	r := newRig()
	r.keeper.manifest.AgentVersion.Spec.Limits = &v1alpha1.LimitsSpec{Timeout: durationpb.New(50 * time.Millisecond)}
	r.keeper.manifest.Run.Status = &v1alpha1.RunStatus{StartedAt: timestamppb.New(time.Now())}
	// A model call that never ends is cut off by the limit.
	slow := &slowModel{}
	out, err, _ := r.run(t, 1, func(c *drone.Config) { c.Model = func(*v1alpha1.RunManifest) drone.Model { return slow } })
	fin := r.keeper.finished()
	if err != nil || out != drone.Finished || len(fin) != 1 || !strings.Contains(fin[0].Message, "time limit") {
		t.Fatalf("outcome %v, err %v, finish %v", out, err, fin)
	}
}

type slowModel struct{}

func (slowModel) Complete(ctx context.Context, _ []drone.Message, _ []drone.ToolSpec) (drone.Reply, error) {
	<-ctx.Done()
	return drone.Reply{}, ctx.Err()
}

func TestToolRefusalsAreResultsTheModelSees(t *testing.T) {
	r := newRig()
	r.model.script = []drone.Reply{
		{ToolCalls: []drone.ToolCall{toolCall("a", "forbidden", `{}`), toolCall("b", "echo", `not json`)}},
		{Content: "ok"},
	}
	r.tools.err = func(name string) error {
		if name == "forbidden" {
			return connect.NewError(connect.CodePermissionDenied, errors.New("no"))
		}
		return nil
	}
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Finished {
		t.Fatalf("outcome %v, err %v", out, err)
	}
	cp, _ := r.mem.Load(context.Background())
	var got []string
	for _, m := range cp.Messages {
		if m.Role == "tool" {
			got = append(got, m.Content)
		}
	}
	if len(got) != 2 || !strings.Contains(got[0], "tool_denied") || !strings.Contains(got[1], "invalid_arguments") {
		t.Fatalf("tool results = %v", got)
	}
	if r.tools.runs["echo"] != 0 {
		t.Fatal("a call with unreadable arguments was sent")
	}
}

func TestToolCallIdsAreMadeUniqueAndKept(t *testing.T) {
	r := newRig()
	r.model.script = []drone.Reply{
		{ToolCalls: []drone.ToolCall{toolCall("", "echo", `{"n":1}`), toolCall("x", "echo", `{"n":2}`), toolCall("x", "echo", `{"n":3}`), toolCall(strings.Repeat("l", 300), "echo", `{}`)}},
		{Content: "ok"},
	}
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Finished {
		t.Fatalf("outcome %v, err %v", out, err)
	}
	cp, _ := r.mem.Load(context.Background())
	seen := map[string]bool{}
	for _, tc := range cp.Messages[2].ToolCalls {
		if tc.ID == "" || len(tc.ID) > 100 || seen[tc.ID] {
			t.Fatalf("tool call id %q", tc.ID)
		}
		seen[tc.ID] = true
	}
	if r.tools.runs["echo"] != 4 {
		t.Fatalf("echo ran %d times, want 4", r.tools.runs["echo"])
	}
}

func TestEpisodicKeysStayUnderTheRunsPrefix(t *testing.T) {
	r := newRig()
	if _, err, _ := r.run(t, 1); err != nil {
		t.Fatal(err)
	}
	if len(r.mem.order) == 0 {
		t.Fatal("nothing was appended")
	}
	for _, k := range r.mem.order {
		if !strings.HasPrefix(k, "run/uid-1/") || strings.Contains(k, "attempt") {
			t.Errorf("dedup key %q is outside the Run's prefix or has the attempt in it", k)
		}
	}
}

func TestAPauseHoldsTheLoopUntilResume(t *testing.T) {
	r := newRig()
	r.model.script = []drone.Reply{{Content: "fine"}}
	var mu sync.Mutex
	paused := true
	r.keeper.signals = []v1alpha1.ControlSignal{v1alpha1.ControlSignal_CONTROL_SIGNAL_PAUSE}
	go func() {
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		paused = false
		mu.Unlock()
		r.keeper.mu.Lock()
		r.keeper.signals = []v1alpha1.ControlSignal{v1alpha1.ControlSignal_CONTROL_SIGNAL_RESUME}
		r.keeper.mu.Unlock()
	}()
	start := time.Now()
	out, err, _ := r.run(t, 1, func(c *drone.Config) { c.HeartbeatInterval = 5 * time.Millisecond })
	if err != nil || out != drone.Finished {
		t.Fatalf("outcome %v, err %v", out, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if paused || time.Since(start) < 50*time.Millisecond {
		t.Fatalf("the loop did not wait for the resume (took %v)", time.Since(start))
	}
}

var errTransport = drone.Unreachable(errors.New("connection refused"))

// A pending answer is asked for again under the same call id until it is
// final, and only the final answer reaches the model. The Drone decides
// nothing about it.
func TestAPendingCallIsAskedForAgainUntilAnswered(t *testing.T) {
	r := newRig()
	r.model.script = []drone.Reply{
		{ToolCalls: []drone.ToolCall{toolCall("a", "echo", `{"x":1}`)}},
		{Content: "ok"},
	}
	r.tools.held = 3
	out, err, _ := r.run(t, 1)
	if err != nil || out != drone.Finished {
		t.Fatalf("outcome %v, err %v", out, err)
	}
	if r.tools.asks["0/a"] != 3 || r.tools.runs["echo"] != 1 {
		t.Fatalf("asks = %v, runs = %v; want three pending answers for call a, then one run", r.tools.asks, r.tools.runs)
	}
	cp, _ := r.mem.Load(context.Background())
	for _, m := range cp.Messages {
		if m.Role == "tool" && (strings.Contains(m.Content, "waiting_for_approval") || !strings.Contains(m.Content, "echoed")) {
			t.Fatalf("the model saw %q", m.Content)
		}
	}
}

// A Keeper without mindD sends no memory in the manifest. The Run still runs
// to its end, and the Drone never asks for a memory client (#91).
func TestARunWithoutMemoryFinishes(t *testing.T) {
	r := newRig()
	r.keeper.manifest.Memory = nil
	called := false
	out, err, died := r.run(t, 1, func(c *drone.Config) {
		c.Memory = func(*v1alpha1.RunManifest) (drone.Memory, error) {
			called = true
			return nil, errors.New("memory: the endpoint must look like http://mind:7777")
		}
	})
	if err != nil || died || out != drone.Finished {
		t.Fatalf("outcome %v, err %v, died %v", out, err, died)
	}
	if called {
		t.Fatal("the Drone built a memory client for a manifest without memory")
	}
	fin := r.keeper.finished()
	if len(fin) != 1 || fin[0].Phase != v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED ||
		fin[0].Result.AsMap()["output"] != "All done." || fin[0].Step != 3 {
		t.Fatalf("finish = %v", fin)
	}
}

// A manifest with memory still goes through Config.Memory, and its error still
// stops the Drone before any model call.
func TestAMemoryErrorStillStopsTheDrone(t *testing.T) {
	r := newRig()
	out, err, died := r.run(t, 1, func(c *drone.Config) {
		c.Memory = func(*v1alpha1.RunManifest) (drone.Memory, error) {
			return nil, errors.New("memory: unreachable")
		}
	})
	if err == nil || died || out == drone.Finished {
		t.Fatalf("outcome %v, err %v, died %v, want an error", out, err, died)
	}
	r.model.mu.Lock()
	calls := len(r.model.asked)
	r.model.mu.Unlock()
	if len(r.keeper.finished()) != 0 || calls != 0 {
		t.Fatalf("finishes %v, model calls %d, want none", r.keeper.finished(), calls)
	}
}

func TestNoMemoryKeepsNothing(t *testing.T) {
	var m drone.NoMemory
	ctx := context.Background()
	if ref, err := m.Save(ctx, drone.Checkpoint{Messages: []drone.Message{{Role: "user"}}}); ref != "" || err != nil {
		t.Fatalf("Save = %q, %v", ref, err)
	}
	if err := m.Append(ctx, drone.Event{DedupKey: "k"}); err != nil {
		t.Fatal(err)
	}
	if cp, err := m.Load(ctx); cp != nil || err != nil {
		t.Fatalf("Load = %v, %v, want nothing", cp, err)
	}
}
