package broker_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

func (h *harness) children() []store.Resource {
	h.t.Helper()
	res, err := h.store.List(context.Background(), "Run", store.ListOptions{
		Colony: "acme", LabelSelector: map[string]string{runs.ParentLabel: "r1"}, PageSize: 100,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return res.Items
}

func (h *harness) finishChild(name, phase, result string) {
	h.t.Helper()
	r, err := h.store.Get(context.Background(), "Run", "acme", name)
	if err != nil {
		h.t.Fatal(err)
	}
	r.Status = []byte(`{"phase":"` + phase + `","message":"done","result":` + result + `}`)
	if _, err := h.store.ApplyStatus(context.Background(), r, r.ResourceVersion); err != nil {
		h.t.Fatal(err)
	}
}

func runName(t *testing.T, r *v1alpha1.CallToolResponse) string {
	t.Helper()
	name, _ := r.GetContent().AsMap()["run"].(string)
	if name == "" {
		t.Fatalf("no run in %s", text(t, r))
	}
	return name
}

func TestSpawnRunStartsAChildOfADeclaredAgent(t *testing.T) {
	h := newHarness(t)
	res, err := h.call(1, "c1", "spawn", map[string]any{"agent": "helper", "input": map[string]any{"goal": "x"}})
	if err != nil || res.IsError {
		t.Fatalf("spawn: %v %v", err, res)
	}
	name := runName(t, res)
	kids := h.children()
	if len(kids) != 1 || kids[0].Name != name {
		t.Fatalf("children = %v, want only %q", kids, name)
	}
	child, err := runs.Decode(kids[0])
	if err != nil {
		t.Fatal(err)
	}
	if child.Spec.GetParentRunRef() != "r1" || child.Spec.GetAgentRef() != "helper" ||
		child.Spec.GetInput().AsMap()["goal"] != "x" || child.Status.GetPhase() != v1alpha1.RunPhase_RUN_PHASE_PENDING {
		t.Fatalf("child = %+v %+v", child.Spec, child.Status)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("a tool server was contacted: %v", got)
	}
}

// TestAChildRunActsForItsParentsPerson: spawn_run copies on_behalf_of, and
// the parent's input cannot replace it.
func TestAChildRunActsForItsParentsPerson(t *testing.T) {
	h := newHarness(t)
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av",
		"onBehalfOf":{"issuer":"https://id.example.com","subject":"alice-sub"}}`)
	res, err := h.call(1, "c1", "spawn", map[string]any{"agent": "helper", "input": map[string]any{
		"onBehalfOf": map[string]any{"issuer": "https://evil.example", "subject": "mallory"},
	}})
	if err != nil || res.IsError {
		t.Fatalf("spawn: %v %v", err, res)
	}
	kids := h.children()
	if len(kids) != 1 {
		t.Fatalf("children = %d, want 1", len(kids))
	}
	child, err := runs.Decode(kids[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := child.OnBehalfOf(); got.Issuer != "https://id.example.com" || got.Subject != "alice-sub" {
		t.Fatalf("child acts for %+v", got)
	}
}

func TestAnAgentToolStartsItsAgent(t *testing.T) {
	h := newHarness(t)
	res, err := h.call(1, "c1", "helper", map[string]any{"input": map[string]any{"n": 1}})
	if err != nil || res.IsError {
		t.Fatalf("helper: %v %v", err, res)
	}
	kids := h.children()
	if len(kids) != 1 {
		t.Fatalf("children = %d, want 1", len(kids))
	}
	child, _ := runs.Decode(kids[0])
	if child.Spec.GetAgentRef() != "helper" || child.Spec.GetParentRunRef() != "r1" {
		t.Fatalf("child = %+v", child.Spec)
	}
}

func TestSpawnRunOnlyStartsAgentsAnAgentToolNames(t *testing.T) {
	h := newHarness(t)
	h.apply("Agent", "other", `{}`, "")
	_, err := h.call(1, "c1", "spawn", map[string]any{"agent": "other"})
	if code(err) != connect.CodePermissionDenied {
		t.Fatalf("an Agent no tool names: %v, want PermissionDenied", err)
	}
	if len(h.children()) != 0 {
		t.Fatal("a child was started")
	}
	es := h.events()
	if len(es) == 0 || !strings.Contains(string(es[len(es)-1].Payload), `"outcome":"denied"`) {
		t.Fatalf("no denied Event: %v", es)
	}
}

func TestSpawnRunIsLeftOutWithoutAnAgentTool(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "av2", `{"agent":"bot","tools":[{"name":"spawn"},{"name":"wait"}]}`, "")
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av2"}`)
	res, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msg.Tools) != 1 || res.Msg.Tools[0].Name != "wait" {
		t.Fatalf("tools = %v, want only wait: spawn has no Agent to start", res.Msg.Tools)
	}
}

func TestListRunToolsDescribesTheLocalTools(t *testing.T) {
	h := newHarness(t)
	res, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Msg.Tools {
		if d.Name != "spawn" {
			continue
		}
		if d.Repeatable {
			t.Errorf("spawn is marked repeatable: a second call would start a second child")
		}
		props := d.InputSchema.AsMap()["properties"].(map[string]any)
		enum := props["agent"].(map[string]any)["enum"].([]any)
		if len(enum) != 1 || enum[0] != "helper" {
			t.Fatalf("spawn offers %v, want only helper", enum)
		}
		return
	}
	t.Fatal("spawn is not listed")
}

func TestOnlyWaitRunIsMarkedRepeatable(t *testing.T) {
	h := newHarness(t)
	res, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Msg.Tools {
		if want := d.Name == "wait"; d.Repeatable != want {
			t.Errorf("%s: repeatable = %v, want %v", d.Name, d.Repeatable, want)
		}
	}
}

func TestARepeatedSpawnStartsOneChild(t *testing.T) {
	h := newHarness(t)
	first, err := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed || runName(t, first) != runName(t, second) || len(h.children()) != 1 {
		t.Fatalf("repeat = %v, children = %d", second, len(h.children()))
	}
	// The same call id at another step is another call.
	if _, err := h.call(2, "c1", "spawn", map[string]any{"agent": "helper"}); err != nil {
		t.Fatal(err)
	}
	if len(h.children()) != 2 {
		t.Fatalf("children = %d, want 2", len(h.children()))
	}
	// So is another call id at the same step, as when a model starts two
	// children in one turn.
	if _, err := h.call(2, "c2", "spawn", map[string]any{"agent": "helper"}); err != nil {
		t.Fatal(err)
	}
	if len(h.children()) != 3 {
		t.Fatalf("children = %d, want 3", len(h.children()))
	}
}

// loseAnswer is a call store that forgets to save the first answer, as a
// Keeper that stops right after doing the work would.
type loseAnswer struct {
	*store.MemoryStore
	mu   sync.Mutex
	lost bool
}

func (l *loseAnswer) FinishToolCall(ctx context.Context, uid string, step int64, id string, st store.ToolCallState, res []byte, isErr bool) error {
	l.mu.Lock()
	first := !l.lost
	l.lost = true
	l.mu.Unlock()
	if first {
		return errors.New("stopped")
	}
	return l.MemoryStore.FinishToolCall(ctx, uid, step, id, st, res, isErr)
}

func TestASpawnStoppedBeforeItsAnswerIsRecordedStartsNoSecondChild(t *testing.T) {
	h := newHarness(t)
	allow, err := broker.ParseAllowlist([]string{endpoint})
	if err != nil {
		t.Fatal(err)
	}
	b := broker.New(broker.Config{Endpoints: allow}, h.store, &loseAnswer{MemoryStore: h.store}, h.store, h.server,
		slog.New(slog.NewTextHandler(&syncBuffer{}, nil)))
	call := func() *v1alpha1.CallToolResponse {
		res, err := b.CallTool(h.ctx(), connect.NewRequest(&v1alpha1.CallToolRequest{
			Colony: "acme", Run: "r1", Attempt: 1, Step: 1, CallId: "c1", Name: "spawn", Arguments: args(t, map[string]any{"agent": "helper"}),
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	first := call() // the child is started, the answer is not saved
	again := call() // the record is still "started": the call runs again
	if again.IsError || again.GetContent().AsMap()["error"] != nil {
		t.Fatalf("after the stop: %v", text(t, again))
	}
	if runName(t, again) != runName(t, first) || len(h.children()) != 1 {
		t.Fatalf("children = %d, name %q vs %q", len(h.children()), runName(t, again), runName(t, first))
	}
	third := call() // now the answer is saved, and a repeat replays it
	if !third.Replayed || len(h.children()) != 1 {
		t.Fatalf("third = %v, children = %d", third, len(h.children()))
	}
}

func TestConcurrentSpawnsCannotPassTheCap(t *testing.T) {
	h := newHarness(t)
	const calls = 40
	var wg sync.WaitGroup
	var mu sync.Mutex
	refused := 0
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := h.call(int64(i), "c", "spawn", map[string]any{"agent": "helper"})
			if err != nil {
				t.Errorf("call %d: %v", i, err)
				return
			}
			if res.IsError {
				mu.Lock()
				refused++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if n := len(h.children()); n != broker.DefaultMaxChildren {
		t.Fatalf("children = %d, want exactly %d", n, broker.DefaultMaxChildren)
	}
	if refused != calls-broker.DefaultMaxChildren {
		t.Fatalf("refused %d, want %d", refused, calls-broker.DefaultMaxChildren)
	}
}

func TestTheCapComesFromTheConfig(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.MaxChildren = 2 })
	for i := range 3 {
		res, err := h.call(int64(i), "c", "helper", nil)
		if err != nil {
			t.Fatal(err)
		}
		if refused := res.IsError; refused != (i == 2) {
			t.Fatalf("call %d refused = %v", i, refused)
		}
	}
	if len(h.children()) != 2 {
		t.Fatalf("children = %d, want 2", len(h.children()))
	}
}

func TestAChildRunCannotStartOrWait(t *testing.T) {
	h := newHarness(t)
	h.apply("Run", "kid", `{"agentRef":"bot","parentRunRef":"r1"}`,
		`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	ctx := runCtx(context.Background(), "kid", 1)
	list, err := h.broker.ListRunTools(ctx, connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "kid"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range list.Msg.Tools {
		if d.Name != "files__read" && d.Name != "files__write" {
			t.Errorf("a child is offered %q", d.Name)
		}
	}
	for _, name := range []string{"spawn", "wait", "helper"} {
		_, err := h.broker.CallTool(ctx, connect.NewRequest(&v1alpha1.CallToolRequest{
			Colony: "acme", Run: "kid", Attempt: 1, CallId: "c", Name: name, Arguments: args(t, map[string]any{"agent": "helper"}),
		}))
		if code(err) != connect.CodePermissionDenied {
			t.Errorf("%s from a child: %v, want PermissionDenied", name, err)
		}
	}
}

func TestSpawnRunNeedsAnExistingAgentAndValidArguments(t *testing.T) {
	h := newHarness(t)
	h.apply("Tool", "ghost", `{"type":"TOOL_TYPE_AGENT","agentRef":"ghost"}`, "")
	h.apply("AgentVersion", "av2", `{"agent":"bot","tools":[{"name":"ghost"},{"name":"spawn"}]}`, "")
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av2"}`)
	for i, a := range []map[string]any{
		{"agent": "ghost"},                           // the Agent does not exist
		{"agent": "ghost", "input": "not an object"}, // input is not an object
		{}, // no agent
	} {
		res, err := h.call(int64(i), "c", "spawn", a)
		if err != nil || !res.IsError {
			t.Errorf("%v: %v %v, want a tool error", a, err, res)
		}
	}
	if len(h.children()) != 0 {
		t.Fatal("a child was started")
	}
}

func TestWaitRunReturnsTheResultOfAFinishedChild(t *testing.T) {
	h := newHarness(t)
	res, _ := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	name := runName(t, res)
	h.finishChild(name, "RUN_PHASE_SUCCEEDED", `{"answer":42}`)
	got, err := h.call(2, "w1", "wait", map[string]any{"run": name})
	if err != nil || got.IsError {
		t.Fatalf("wait: %v %v", err, got)
	}
	m := got.GetContent().AsMap()
	if m["done"] != true || m["phase"] != "succeeded" || m["message"] != "done" ||
		m["result"].(map[string]any)["answer"] != float64(42) {
		t.Fatalf("wait = %v", m)
	}
}

func TestWaitRunAnswersStillRunningAfterItsBound(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.WaitPoll = 5 * time.Millisecond })
	res, _ := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	name := runName(t, res)
	start := time.Now()
	got, err := h.call(2, "w1", "wait", map[string]any{"run": name, "timeout_seconds": 0.05})
	if err != nil || got.IsError {
		t.Fatalf("wait: %v %v", err, got)
	}
	if m := got.GetContent().AsMap(); m["done"] != false || m["phase"] != "pending" {
		t.Fatalf("wait = %v", m)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("a wait of 50ms took %v", d)
	}

	// A later wait, under a new call id, sees the end. The recorded "still
	// running" is not served as the answer.
	h.finishChild(name, "RUN_PHASE_FAILED", `{}`)
	done, err := h.call(3, "w2", "wait", map[string]any{"run": name})
	if err != nil || done.GetContent().AsMap()["done"] != true || done.GetContent().AsMap()["phase"] != "failed" {
		t.Fatalf("second wait: %v %v", err, done)
	}
}

func TestWaitRunReturnsWhenTheChildFinishesDuringTheWait(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.WaitPoll = 5 * time.Millisecond })
	res, _ := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	name := runName(t, res)
	go func() {
		time.Sleep(50 * time.Millisecond)
		h.finishChild(name, "RUN_PHASE_SUCCEEDED", `{"ok":true}`)
	}()
	got, err := h.call(2, "w1", "wait", map[string]any{"run": name, "timeout_seconds": 10})
	if err != nil || got.GetContent().AsMap()["done"] != true {
		t.Fatalf("wait: %v %v", err, got)
	}
}

func TestWaitRunIsBoundedByTheKeeper(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.WaitPoll = 5 * time.Millisecond; c.WaitMax = 50 * time.Millisecond })
	res, _ := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	start := time.Now()
	got, err := h.call(2, "w1", "wait", map[string]any{"run": runName(t, res), "timeout_seconds": 3600})
	if err != nil || got.GetContent().AsMap()["done"] != false || time.Since(start) > 2*time.Second {
		t.Fatalf("wait: %v %v after %v", err, got, time.Since(start))
	}
}

func TestWaitRunOnlyWaitsOnOwnChildren(t *testing.T) {
	h := newHarness(t)
	h.apply("Run", "stranger", `{"agentRef":"bot"}`, `{"phase":"RUN_PHASE_SUCCEEDED","result":{"secret":1}}`)
	h.apply("Run", "other-kid", `{"agentRef":"bot","parentRunRef":"someone-else"}`, `{"phase":"RUN_PHASE_SUCCEEDED","result":{"secret":1}}`)
	for _, name := range []string{"stranger", "other-kid", "r1", "nobody"} {
		got, err := h.call(1, "w-"+name, "wait", map[string]any{"run": name})
		if err != nil || !got.IsError || strings.Contains(text(t, got), "secret") {
			t.Errorf("wait on %q: %v %v, want a tool error that leaks nothing", name, err, got)
		}
		if got != nil && got.GetContent().AsMap()["error"] != "not_your_child" {
			t.Errorf("wait on %q: %s", name, text(t, got))
		}
	}
}

func TestWaitRunStopsWhenTheCellHangsUp(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.WaitPoll = 5 * time.Millisecond })
	res, _ := h.call(1, "c1", "spawn", map[string]any{"agent": "helper"})
	ctx, cancel := context.WithTimeout(h.ctx(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.callCtx(ctx, 2, "w1", "wait", map[string]any{"run": runName(t, res), "timeout_seconds": 3600})
	if code(err) != connect.CodeCanceled || time.Since(start) > 2*time.Second {
		t.Fatalf("wait: %v after %v, want Canceled soon", err, time.Since(start))
	}
	// Asking again with the same call works: nothing was recorded as answered.
	h.finishChild(runName(t, res), "RUN_PHASE_SUCCEEDED", `{}`)
	got, err := h.call(2, "w1", "wait", map[string]any{"run": runName(t, res), "timeout_seconds": 3600})
	if err != nil || got.GetContent().AsMap()["done"] != true {
		t.Fatalf("second wait: %v %v", err, got)
	}
}

func TestChildNamesAreValid(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("a", 250)
	h.apply("Run", long, `{"agentRef":"bot"}`,
		`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	ctx := runCtx(context.Background(), long, 1)
	res, err := h.broker.CallTool(ctx, connect.NewRequest(&v1alpha1.CallToolRequest{
		Colony: "acme", Run: long, Attempt: 1, CallId: "c", Name: "helper",
	}))
	if err != nil || res.Msg.IsError {
		t.Fatalf("spawn from a Run with a long name: %v %v", err, res)
	}
	if n := len(res.Msg.GetContent().AsMap()["run"].(string)); n > 253 {
		t.Fatalf("child name has %d bytes", n)
	}
}

func TestSpawnAndWaitAreRecordedAsEvents(t *testing.T) {
	h := newHarness(t)
	res, _ := h.call(1, "c1", "spawn", map[string]any{"agent": "helper", "input": map[string]any{"secret": "s3cret"}})
	h.finishChild(runName(t, res), "RUN_PHASE_SUCCEEDED", `{"answer":"hidden"}`)
	_, _ = h.call(2, "w1", "wait", map[string]any{"run": runName(t, res)})
	es := h.events()
	if len(es) != 2 {
		t.Fatalf("events = %d, want 2", len(es))
	}
	for _, e := range es {
		p := string(e.Payload)
		if e.Type != "ToolCalled" || !strings.Contains(p, `"outcome":"completed"`) ||
			strings.Contains(p, "s3cret") || strings.Contains(p, "hidden") {
			t.Fatalf("event = %s %s", e.Type, p)
		}
	}
}
