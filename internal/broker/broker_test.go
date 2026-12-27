package broker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

const endpoint = "http://tools.example:9000/mcp"

// server is a tool server a test controls. It records every call it gets.
type server struct {
	mu    sync.Mutex
	calls []string // "<tool>:<json arguments>"
	lists int
	// creds are the credentials of every list and call, in order.
	creds []broker.Credential
	tools []broker.ServerTool
	// call answers a call. The default answers "ok".
	call func(ctx context.Context, tool string, args map[string]any) (broker.CallResult, error)
	list func() ([]broker.ServerTool, error)
}

func newServer() *server {
	obj := map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}
	return &server{tools: []broker.ServerTool{
		{Name: "read", Description: "Reads a file.", InputSchema: obj},
		{Name: "write", Description: "Writes a file.", InputSchema: obj},
		{Name: "delete", Description: "Deletes a file.", InputSchema: obj},
	}}
}

func (s *server) ListTools(_ context.Context, target broker.Target) ([]broker.ServerTool, error) {
	ep := target.Endpoint
	s.mu.Lock()
	s.lists++
	s.creds = append(s.creds, target.Credential)
	list := s.list
	tools := s.tools
	s.mu.Unlock()
	if ep != endpoint {
		return nil, fmt.Errorf("unexpected endpoint %q", ep)
	}
	if list != nil {
		return list()
	}
	return tools, nil
}

func (s *server) CallTool(ctx context.Context, target broker.Target, tool string, args map[string]any) (broker.CallResult, error) {
	ep := target.Endpoint
	b, _ := json.Marshal(args)
	s.mu.Lock()
	s.calls = append(s.calls, tool+":"+string(b))
	s.creds = append(s.creds, target.Credential)
	call := s.call
	s.mu.Unlock()
	if ep != endpoint {
		return broker.CallResult{}, fmt.Errorf("unexpected endpoint %q", ep)
	}
	if call != nil {
		return call(ctx, tool, args)
	}
	return broker.CallResult{Content: map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}}, nil
}

func (s *server) credentials() []broker.Credential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]broker.Credential(nil), s.creds...)
}

func (s *server) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

type harness struct {
	t      *testing.T
	store  *store.MemoryStore
	server *server
	broker *broker.Broker
	run    store.Resource
	// log is what the Broker logged.
	log *syncBuffer
}

func newHarness(t *testing.T, mutate ...func(*broker.Config)) *harness {
	t.Helper()
	h := &harness{t: t, store: store.NewMemoryStore(), server: newServer()}
	allow, err := broker.ParseAllowlist([]string{"http://tools.example:9000/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := broker.Config{Endpoints: allow, CallTimeout: 5 * time.Second}
	for _, m := range mutate {
		m(&cfg)
	}
	h.log = &syncBuffer{}
	h.broker = broker.New(cfg, h.store, h.store, h.store, h.server, slog.New(slog.NewTextHandler(h.log, nil)))

	h.apply("Tool", "files", fmt.Sprintf(`{"type":"TOOL_TYPE_MCP","endpoint":%q}`, endpoint), "")
	h.apply("Tool", "spawn", `{"type":"TOOL_TYPE_BUILTIN","builtin":"spawn_run"}`, "")
	h.apply("Tool", "wait", `{"type":"TOOL_TYPE_BUILTIN","builtin":"wait_run"}`, "")
	h.apply("Tool", "helper", `{"type":"TOOL_TYPE_AGENT","agentRef":"helper","description":"Does a chore."}`, "")
	h.apply("Agent", "helper", `{}`, "")
	h.apply("AgentVersion", "av", `{"agent":"bot","tools":[
		{"name":"files","config":{"tools":"read, write"}},
		{"name":"spawn"},{"name":"wait"},{"name":"helper"},{"name":"missing"}]}`, "")
	h.run = h.apply("Run", "r1", `{"agentRef":"bot"}`,
		`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	return h
}

func (h *harness) apply(kind, name, spec, status string) store.Resource {
	h.t.Helper()
	r := store.Resource{Kind: kind, Colony: "acme", Name: name, Spec: []byte(spec)}
	if status != "" {
		r.Status = []byte(status)
	}
	out, err := h.store.Apply(context.Background(), r, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *harness) setStatus(status string) {
	h.t.Helper()
	r, err := h.store.Get(context.Background(), "Run", "acme", "r1")
	if err != nil {
		h.t.Fatal(err)
	}
	r.Status = []byte(status)
	if _, err := h.store.ApplyStatus(context.Background(), r, r.ResourceVersion); err != nil {
		h.t.Fatal(err)
	}
}

func runCtx(ctx context.Context, run string, attempt int32) context.Context {
	return identity.WithPrincipal(ctx, identity.Principal{Kind: identity.KindRun, Colony: "acme", Run: run, Attempt: attempt})
}

func (h *harness) ctx() context.Context { return runCtx(context.Background(), "r1", 1) }

func args(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (h *harness) callCtx(ctx context.Context, step int64, id, name string, a map[string]any) (*v1alpha1.CallToolResponse, error) {
	res, err := h.broker.CallTool(ctx, connect.NewRequest(&v1alpha1.CallToolRequest{
		Colony: "acme", Run: "r1", Attempt: 1, Step: step, CallId: id, Name: name, Arguments: args(h.t, a),
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (h *harness) call(step int64, id, name string, a map[string]any) (*v1alpha1.CallToolResponse, error) {
	return h.callCtx(h.ctx(), step, id, name, a)
}

func code(err error) connect.Code {
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

func (h *harness) events() []store.Event {
	h.t.Helper()
	es, err := h.store.ListEvents(context.Background(), "acme", "r1", 0, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	return es
}

func text(t *testing.T, r *v1alpha1.CallToolResponse) string {
	t.Helper()
	b, err := json.Marshal(r.GetContent().AsMap())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestListRunToolsOffersOnlyWhatTheAgentVersionAllows(t *testing.T) {
	h := newHarness(t)
	res, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range res.Msg.Tools {
		names = append(names, d.Name)
		if d.Description == "" || d.InputSchema.AsMap()["type"] != "object" {
			t.Errorf("%s: description %q schema %v", d.Name, d.Description, d.InputSchema)
		}
	}
	// "delete" exists on the server but is not allowed, and the declared Tool
	// that does not exist is left out.
	if strings.Join(names, ",") != "files__read,files__write,spawn,wait,helper" {
		t.Fatalf("tools = %v", names)
	}
}

func TestListRunToolsBoundsWhatTheServerSays(t *testing.T) {
	h := newHarness(t)
	h.server.tools = []broker.ServerTool{
		{Name: "read", Description: strings.Repeat("é", 5000), InputSchema: map[string]any{"type": "object"}},
		{Name: "write", Description: "w", InputSchema: map[string]any{"type": "string"}},
	}
	res, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		t.Fatal(err)
	}
	var files []*v1alpha1.ToolDescriptor
	for _, d := range res.Msg.Tools {
		if strings.HasPrefix(d.Name, "files__") {
			files = append(files, d)
		}
	}
	if len(files) != 1 || files[0].Name != "files__read" {
		t.Fatalf("tools = %v, want only files__read (write has no object schema)", files)
	}
	if d := files[0].Description; len(d) > 2048 || !strings.HasPrefix(d, "é") || strings.ContainsRune(d, '�') {
		t.Fatalf("description is %d bytes, valid=%v", len(d), !strings.ContainsRune(d, '�'))
	}
}

func TestListRunToolsNeedsAReachableAllowedServer(t *testing.T) {
	h := newHarness(t)
	h.server.list = func() ([]broker.ServerTool, error) { return nil, errors.New("down") }
	_, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if code(err) != connect.CodeUnavailable {
		t.Fatalf("a server that is down: %v, want Unavailable", err)
	}
	if strings.Contains(err.Error(), "down") || strings.Contains(err.Error(), "tools.example") {
		t.Fatalf("the error tells the Cell about the server: %v", err)
	}

	// A Tool whose endpoint the Keeper does not allow is never contacted.
	h2 := newHarness(t, func(c *broker.Config) { c.Endpoints = broker.Allowlist{} })
	_, err = h2.broker.ListRunTools(h2.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if code(err) != connect.CodeFailedPrecondition || h2.server.lists != 0 {
		t.Fatalf("a server that is not allowed: %v, lists = %d", err, h2.server.lists)
	}
}

func TestACallIsSentOnceWithItsArguments(t *testing.T) {
	h := newHarness(t)
	res, err := h.call(4, "call_1", "files__read", map[string]any{"path": "/a"})
	if err != nil || res.IsError || res.Replayed {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := h.server.seen(); len(got) != 1 || got[0] != `read:{"path":"/a"}` {
		t.Fatalf("the server saw %v", got)
	}
	if !strings.Contains(text(t, res), `"text":"ok"`) {
		t.Fatalf("content = %s", text(t, res))
	}
}

func TestACallIsRecordedAsAnEventWithoutItsContent(t *testing.T) {
	h := newHarness(t)
	if _, err := h.call(4, "call_1", "files__read", map[string]any{"path": "/secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.call(4, "call_1", "files__read", map[string]any{"path": "/secret"}); err != nil {
		t.Fatal(err)
	}
	es := h.events()
	if len(es) != 2 {
		t.Fatalf("%d events, want 2 (the call and its replay)", len(es))
	}
	var first, second map[string]any
	_ = json.Unmarshal(es[0].Payload, &first)
	_ = json.Unmarshal(es[1].Payload, &second)
	if es[0].Type != "ToolCalled" || first["tool"] != "files__read" || first["call_id"] != "call_1" ||
		first["outcome"] != "completed" || first["replayed"] != false || first["attempt"] != float64(1) || first["step"] != float64(4) {
		t.Fatalf("first event = %s", es[0].Payload)
	}
	if second["replayed"] != true {
		t.Fatalf("second event = %s", es[1].Payload)
	}
	for _, e := range es {
		if strings.Contains(string(e.Payload), "secret") || strings.Contains(string(e.Payload), `"ok"`) {
			t.Fatalf("an Event carries tool content: %s", e.Payload)
		}
	}
}

func TestATestRetryExecutesOnce(t *testing.T) {
	h := newHarness(t)
	first, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		again, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
		if err != nil || !again.Replayed || text(t, again) != text(t, first) {
			t.Fatalf("repeat: %+v, %v", again, err)
		}
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server ran the call %d times, want 1", n)
	}
	// Another step, or another call id, is another call.
	if _, err := h.call(3, "call_1", "files__write", map[string]any{"path": "/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.call(2, "call_2", "files__write", map[string]any{"path": "/a"}); err != nil {
		t.Fatal(err)
	}
	if n := len(h.server.seen()); n != 3 {
		t.Fatalf("the server saw %d calls, want 3", n)
	}
}

func TestARepeatIsServedAfterTheRunMovedToAnotherAttempt(t *testing.T) {
	h := newHarness(t)
	first, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil {
		t.Fatal(err)
	}
	// The Cell is replaced. The new one repeats the step it resumes from.
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":2,"agentVersionRef":"av"}`)
	res, err := h.broker.CallTool(runCtx(context.Background(), "r1", 2), connect.NewRequest(&v1alpha1.CallToolRequest{
		Colony: "acme", Run: "r1", Attempt: 2, Step: 2, CallId: "call_1", Name: "files__write", Arguments: args(t, map[string]any{"path": "/a"}),
	}))
	if err != nil || !res.Msg.Replayed || text(t, res.Msg) != text(t, first) {
		t.Fatalf("%+v, %v", res, err)
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("a new attempt ran a recorded call again: %d calls", n)
	}
}

func TestACallIdUsedForAnotherCallIsRefused(t *testing.T) {
	h := newHarness(t)
	if _, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		tool string
		args map[string]any
	}{
		"other arguments": {"files__write", map[string]any{"path": "/b"}},
		"other tool":      {"files__read", map[string]any{"path": "/a"}},
	} {
		if _, err := h.call(2, "call_1", c.tool, c.args); code(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want 1", n)
	}
}

func TestToolsTheAgentVersionDoesNotDeclareAreDenied(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{
		"files__delete",     // on the server, not allowed by the AgentVersion
		"delete",            // no such name
		"files",             // the Tool, not one of its tools
		"files__",           // empty remote name
		"other__read",       // a Tool the AgentVersion does not name
		"spawn_run",         // the built-in, but under no name the AgentVersion gave
		"missing__x",        // declared Tool that does not exist
		"files__read ",      // near miss
		"FILES__read",       // case matters
		"files__../../read", // not a name at all
	} {
		_, err := h.call(1, "call_x", name, nil)
		if code(err) != connect.CodePermissionDenied {
			t.Errorf("%q: %v, want PermissionDenied", name, err)
		}
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("the server was contacted for denied calls: %v", got)
	}
	es := h.events()
	if len(es) == 0 || !strings.Contains(string(es[0].Payload), `"outcome":"denied"`) {
		t.Fatalf("a denied call left no record: %v", es)
	}
}

func TestACallToAServerTheKeeperDoesNotAllowIsNotSent(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.Endpoints = broker.Allowlist{} })
	if _, err := h.call(1, "call_1", "files__read", nil); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("the server was contacted: %v", got)
	}
}

// The Keeper stopped after it recorded the call and before it saw an answer.
func TestACallThatWasStartedButHasNoAnswerIsNotRunAgain(t *testing.T) {
	h := newHarness(t)
	fp := mustFingerprint(t, "files__write", map[string]any{"path": "/a"})
	if _, created, err := h.store.BeginToolCall(context.Background(), store.ToolCall{
		RunUID: h.run.UID, Step: 2, CallID: "call_1", Colony: "acme", Run: "r1", Attempt: 1, Tool: "files__write", Fingerprint: fp,
	}); err != nil || !created {
		t.Fatalf("setup: created=%v, %v", created, err)
	}
	for range 2 {
		res, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !res.Replayed || res.Content.AsMap()["error"] != "outcome_unknown" {
			t.Fatalf("res = %+v", res)
		}
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("the call was sent: %v", got)
	}
	rec, err := h.store.GetToolCall(context.Background(), h.run.UID, 2, "call_1")
	if err != nil || rec.State != store.ToolCallUnknown {
		t.Fatalf("record = %+v, %v", rec, err)
	}
}

// mustFingerprint asks the Broker what it would record, by recording a call
// against a throwaway server and reading it back.
func mustFingerprint(t *testing.T, name string, a map[string]any) string {
	t.Helper()
	h := newHarness(t)
	if _, err := h.call(0, "probe", name, a); err != nil {
		t.Fatal(err)
	}
	rec, err := h.store.GetToolCall(context.Background(), h.run.UID, 0, "probe")
	if err != nil {
		t.Fatal(err)
	}
	return rec.Fingerprint
}

func TestAnUnknownOutcomeIsReportedAndNeverRepeated(t *testing.T) {
	h := newHarness(t)
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		return broker.CallResult{}, errors.New("connection reset by peer")
	}
	for i := range 3 {
		res, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || res.Content.AsMap()["error"] != "outcome_unknown" || res.Replayed != (i > 0) {
			t.Fatalf("attempt %d: %+v", i, res)
		}
		if strings.Contains(text(t, res), "reset by peer") {
			t.Fatalf("the Cell is told why: %s", text(t, res))
		}
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want 1", n)
	}
	if es := h.events(); len(es) != 3 || !strings.Contains(string(es[0].Payload), `"outcome":"unknown"`) {
		t.Fatalf("events = %v", es)
	}
}

func TestAServerThatCouldNotBeReachedIsAFailureNotAnUnknown(t *testing.T) {
	h := newHarness(t)
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		return broker.CallResult{}, fmt.Errorf("%w: connection refused", broker.ErrNotSent)
	}
	res, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil || !res.IsError || res.Content.AsMap()["error"] != "tool_unreachable" {
		t.Fatalf("%+v, %v", res, err)
	}
	// The failure is recorded, so a repeat of the same call gets the same
	// answer. The model may call again as a new call.
	again, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil || !again.Replayed || again.Content.AsMap()["error"] != "tool_unreachable" {
		t.Fatalf("%+v, %v", again, err)
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want 1", n)
	}
}

func TestAnAnswerWithAnErrorOfItsOwnIsPassedOn(t *testing.T) {
	h := newHarness(t)
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		return broker.CallResult{Content: map[string]any{"content": []any{map[string]any{"type": "text", "text": "no such file"}}}, IsError: true}, nil
	}
	res, err := h.call(2, "call_1", "files__read", map[string]any{"path": "/a"})
	if err != nil || !res.IsError || !strings.Contains(text(t, res), "no such file") {
		t.Fatalf("%+v, %v", res, err)
	}
	if es := h.events(); !strings.Contains(string(es[0].Payload), `"outcome":"completed"`) || !strings.Contains(string(es[0].Payload), `"is_error":true`) {
		t.Fatalf("event = %s", es[0].Payload)
	}
}

func TestAProtocolErrorFromTheServerIsAFailure(t *testing.T) {
	h := newHarness(t)
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		return broker.CallResult{}, &broker.RejectedError{Code: -32602, Message: "bad path"}
	}
	res, err := h.call(2, "call_1", "files__read", nil)
	if err != nil || !res.IsError || res.Content.AsMap()["error"] != "tool_rejected" || !strings.Contains(text(t, res), "bad path") {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestAnAnswerThatIsTooLargeIsDropped(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.MaxResultBytes = 1000 })
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		return broker.CallResult{Content: map[string]any{"text": strings.Repeat("x", 5000)}}, nil
	}
	res, err := h.call(2, "call_1", "files__read", nil)
	if err != nil || !res.IsError || res.Content.AsMap()["error"] != "result_too_large" || len(text(t, res)) > 1000 {
		t.Fatalf("%+v, %v", res, err)
	}
	rec, _ := h.store.GetToolCall(context.Background(), h.run.UID, 2, "call_1")
	if len(rec.Result) > 1000 {
		t.Fatalf("the stored result has %d bytes", len(rec.Result))
	}
}

func TestAnIdenticalCallWhileTheFirstRunsIsToldToAskAgain(t *testing.T) {
	h := newHarness(t)
	entered, release := make(chan struct{}), make(chan struct{})
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		entered <- struct{}{}
		<-release
		return broker.CallResult{Content: map[string]any{"text": "done"}}, nil
	}
	first := make(chan error, 1)
	var firstRes *v1alpha1.CallToolResponse
	go func() {
		var err error
		firstRes, err = h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
		first <- err
	}()
	<-entered

	if _, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"}); code(err) != connect.CodeUnavailable {
		t.Fatalf("a repeat while the call runs: %v, want Unavailable", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	res, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil || !res.Replayed || text(t, res) != text(t, firstRes) {
		t.Fatalf("after it finished: %+v, %v", res, err)
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want 1", n)
	}
}

func TestManyIdenticalCallsAtOnceRunOnce(t *testing.T) {
	h := newHarness(t)
	h.server.call = func(context.Context, string, map[string]any) (broker.CallResult, error) {
		time.Sleep(50 * time.Millisecond)
		return broker.CallResult{Content: map[string]any{"text": "done"}}, nil
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"}); err != nil && code(err) != connect.CodeUnavailable {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want 1", n)
	}
}

// A Cell that hangs up does not lose the answer: the call is not cancelled,
// and its result is there for the repeat.
func TestTheAnswerIsKeptWhenTheCellHangsUp(t *testing.T) {
	h := newHarness(t)
	entered, release := make(chan struct{}), make(chan struct{})
	h.server.call = func(ctx context.Context, _ string, _ map[string]any) (broker.CallResult, error) {
		entered <- struct{}{}
		<-release
		if ctx.Err() != nil {
			return broker.CallResult{}, ctx.Err()
		}
		return broker.CallResult{Content: map[string]any{"text": "done"}}, nil
	}
	ctx, cancel := context.WithCancel(h.ctx())
	done := make(chan struct{})
	go func() {
		_, _ = h.callCtx(ctx, 2, "call_1", "files__write", map[string]any{"path": "/a"})
		close(done)
	}()
	<-entered
	cancel()
	close(release)
	<-done
	res, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil || !res.Replayed || res.IsError || !strings.Contains(text(t, res), "done") {
		t.Fatalf("%+v, %v", res, err)
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want 1", n)
	}
}

func TestACallThatTakesTooLongHasAnUnknownOutcome(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.CallTimeout = 100 * time.Millisecond })
	h.server.call = func(ctx context.Context, _ string, _ map[string]any) (broker.CallResult, error) {
		<-ctx.Done()
		return broker.CallResult{}, ctx.Err()
	}
	res, err := h.call(2, "call_1", "files__write", map[string]any{"path": "/a"})
	if err != nil || !res.IsError || res.Content.AsMap()["error"] != "outcome_unknown" {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestOnlyTheCurrentRunningAttemptMayUseTools(t *testing.T) {
	h := newHarness(t)
	h.apply("Run", "r2", `{"agentRef":"bot"}`, `{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	ok := func(t *testing.T) {
		t.Helper()
		if _, err := h.call(1, "ok", "files__read", nil); err != nil {
			t.Fatal(err)
		}
	}
	ok(t)

	for name, c := range map[string]struct {
		ctx    context.Context
		colony string
		run    string
		want   connect.Code
	}{
		"no credential":      {context.Background(), "acme", "r1", connect.CodePermissionDenied},
		"an operator":        {identity.WithPrincipal(context.Background(), identity.Principal{Kind: identity.KindOperator, Colony: "acme"}), "acme", "r1", connect.CodePermissionDenied},
		"a bootstrap token":  {identity.WithPrincipal(context.Background(), identity.Principal{Kind: identity.KindBootstrap, Colony: "acme", Run: "r1", Attempt: 1}), "acme", "r1", connect.CodePermissionDenied},
		"another Run":        {runCtx(context.Background(), "r2", 1), "acme", "r1", connect.CodePermissionDenied},
		"another Colony":     {identity.WithPrincipal(context.Background(), identity.Principal{Kind: identity.KindRun, Colony: "other", Run: "r1", Attempt: 1}), "acme", "r1", connect.CodePermissionDenied},
		"a replaced attempt": {runCtx(context.Background(), "r1", 2), "acme", "r1", connect.CodeFailedPrecondition},
	} {
		_, err := h.broker.CallTool(c.ctx, connect.NewRequest(&v1alpha1.CallToolRequest{Colony: c.colony, Run: c.run, Attempt: 1, CallId: "x", Name: "files__read"}))
		if code(err) != c.want {
			t.Errorf("CallTool with %s: %v, want %v", name, err, c.want)
		}
		_, err = h.broker.ListRunTools(c.ctx, connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: c.colony, Run: c.run}))
		if code(err) != c.want {
			t.Errorf("ListRunTools with %s: %v, want %v", name, err, c.want)
		}
	}

	for name, status := range map[string]string{
		"not bootstrapped": `{"phase":"RUN_PHASE_SCHEDULING","attempt":1,"agentVersionRef":"av"}`,
		"paused":           `{"phase":"RUN_PHASE_PAUSED","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`,
		"succeeded":        `{"phase":"RUN_PHASE_SUCCEEDED","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`,
		"failed":           `{"phase":"RUN_PHASE_FAILED","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`,
		"a newer attempt":  `{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":2,"agentVersionRef":"av"}`,
	} {
		h.setStatus(status)
		if _, err := h.call(9, "call_"+name, "files__read", nil); code(err) != connect.CodeFailedPrecondition {
			t.Errorf("%s: %v, want FailedPrecondition", name, err)
		}
		if _, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"})); code(err) != connect.CodeFailedPrecondition {
			t.Errorf("list, %s: %v, want FailedPrecondition", name, err)
		}
	}
	if n := len(h.server.seen()); n != 1 {
		t.Fatalf("the server saw %d calls, want only the first", n)
	}
}

// Each part of "the current, running attempt" is checked on its own: these
// statuses differ from the credential's attempt in one field only.
func TestEachPartOfTheAttemptCheckMatters(t *testing.T) {
	h := newHarness(t)
	for name, c := range map[string]struct {
		status  string
		attempt int32
	}{
		"the Run's attempt is another one":     {`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":2,"agentVersionRef":"av"}`, 2},
		"the attempt has not bootstrapped":     {`{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":1,"agentVersionRef":"av"}`, 2},
		"the attempt that bootstrapped is old": {`{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":2,"agentVersionRef":"av"}`, 1},
	} {
		h.setStatus(c.status)
		ctx := runCtx(context.Background(), "r1", c.attempt)
		_, err := h.broker.CallTool(ctx, connect.NewRequest(&v1alpha1.CallToolRequest{Colony: "acme", Run: "r1", Attempt: c.attempt, CallId: "x", Name: "files__read"}))
		_, lerr := h.broker.ListRunTools(ctx, connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
		if code(err) != connect.CodeFailedPrecondition || code(lerr) != connect.CodeFailedPrecondition {
			t.Errorf("%s: %v / %v, want FailedPrecondition", name, err, lerr)
		}
	}
	if n := len(h.server.seen()); n != 0 {
		t.Fatalf("the server saw %d calls", n)
	}
}

func TestACancelledRunMakesNoCalls(t *testing.T) {
	h := newHarness(t)
	r, err := h.store.Get(context.Background(), "Run", "acme", "r1")
	if err != nil {
		t.Fatal(err)
	}
	r.Spec = []byte(`{"agentRef":"bot","cancel":true}`)
	if _, err := h.store.Apply(context.Background(), r, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.call(1, "call_1", "files__read", nil); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
}

func TestBadRequestsAreRefused(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("x", 200)
	for name, req := range map[string]*v1alpha1.CallToolRequest{
		"no call id":    {Name: "files__read"},
		"long call id":  {CallId: long, Name: "files__read"},
		"negative step": {CallId: "x", Step: -1, Name: "files__read"},
		"no name":       {CallId: "x"},
		"long name":     {CallId: "x", Name: long},
	} {
		req.Colony, req.Run, req.Attempt = "acme", "r1", 1
		if _, err := h.broker.CallTool(h.ctx(), connect.NewRequest(req)); code(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
}

func TestEndpointAllowlist(t *testing.T) {
	a, err := broker.ParseAllowlist([]string{"http://tools.example:9000/mcp", "https://other.example"})
	if err != nil {
		t.Fatal(err)
	}
	for ep, want := range map[string]bool{
		"http://tools.example:9000/mcp":          true,
		"http://TOOLS.example:9000/mcp":          true,
		"http://tools.example:9000/mcp/":         true,
		"http://tools.example:9000/mcp/sub":      true,
		"https://other.example":                  true,
		"https://other.example/anything":         true,
		"http://tools.example:9000/mcpx":         false,
		"http://tools.example:9000/":             false,
		"http://tools.example:9000":              false,
		"https://tools.example:9000/mcp":         false,
		"http://tools.example:9001/mcp":          false,
		"http://tools.example/mcp":               false,
		"http://tools.example:9000/mcp/../admin": false,
		"http://tools.example:9000/mcp/%2e%2e/a": false,
		"http://tools.example.evil:9000/mcp":     false,
		"http://user@tools.example:9000/mcp":     false,
		"http://tools.example:9000/mcp?x=1":      false,
		"http://169.254.169.254/latest":          false,
		"file:///etc/passwd":                     false,
		"":                                       false,
		"not a url":                              false,
	} {
		if got := a.Allows(ep); got != want {
			t.Errorf("Allows(%q) = %v, want %v", ep, got, want)
		}
	}
	if (broker.Allowlist{}).Allows("http://tools.example:9000/mcp") {
		t.Error("an empty allowlist allows a server")
	}
	for _, bad := range []string{"", "ftp://x", "http://", "http://u:p@x", "http://x?q=1", "http://x#f", "x"} {
		if _, err := broker.ParseAllowlist([]string{bad}); err == nil {
			t.Errorf("ParseAllowlist(%q) succeeded", bad)
		}
	}
}
