package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// stub is a provider a test controls.
type stub struct {
	mu       sync.Mutex
	requests [][]byte
	// usage is returned with each reply; nil reports none.
	usage *gateway.TokenCount
	err   error
	body  string
	// entered receives once per call, and hold delays the reply until closed.
	entered chan struct{}
	hold    chan struct{}
	ctxErr  error
}

func newStub() *stub {
	return &stub{usage: &gateway.TokenCount{Input: 10, Output: 5, Total: 15}, body: `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`}
}

func (s *stub) Complete(ctx context.Context, request []byte) (gateway.Response, error) {
	s.mu.Lock()
	s.requests = append(s.requests, bytes.Clone(request))
	entered, hold := s.entered, s.hold
	s.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if hold != nil {
		<-hold
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctxErr = ctx.Err()
	if s.err != nil {
		return gateway.Response{}, s.err
	}
	var u *gateway.TokenCount
	if s.usage != nil {
		c := *s.usage
		u = &c
	}
	return gateway.Response{Body: []byte(s.body), Usage: u}, nil
}

func (s *stub) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *stub) last(t *testing.T) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		t.Fatal("the provider was not called")
	}
	var out map[string]any
	if err := json.Unmarshal(s.requests[len(s.requests)-1], &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type ledger struct {
	*store.MemoryStore
	mu     sync.Mutex
	addErr error
}

func (l *ledger) AddUsage(ctx context.Context, uid, colony, run string, d store.Usage) (store.Usage, error) {
	l.mu.Lock()
	err := l.addErr
	l.mu.Unlock()
	if err != nil {
		return store.Usage{}, err
	}
	return l.MemoryStore.AddUsage(ctx, uid, colony, run, d)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t        *testing.T
	store    *ledger
	issuer   *identity.Issuer
	provider *stub
	server   *httptest.Server
	logs     *syncBuffer
}

const hive = "test"

// newHarness has two running Runs, r1 and r2, in Colony acme, allowed the
// model "small" of provider "p".
func newHarness(t *testing.T, providers map[string]gateway.Provider, limits string, mutate ...func(*gateway.Config)) *harness {
	t.Helper()
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier(hive, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, store: &ledger{MemoryStore: store.NewMemoryStore()}, issuer: identity.NewIssuer(hive, key), provider: newStub(), logs: &syncBuffer{}}
	if providers == nil {
		providers = map[string]gateway.Provider{"p": h.provider}
	}
	cfg := gateway.Config{Providers: providers, Events: h.store}
	for _, m := range mutate {
		m(&cfg)
	}
	g, err := gateway.New(cfg, verifier, h.store, h.store,
		slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	h.server = httptest.NewServer(g)
	t.Cleanup(h.server.Close)
	if limits == "" {
		limits = "{}"
	}
	h.agentVersion("av", fmt.Sprintf(`{"agent":"bot","model":{"provider":"p","name":"small"},"limits":%s}`, limits))
	for _, name := range []string{"r1", "r2"} {
		h.newRun(name, "av")
	}
	return h
}

func (h *harness) agentVersion(name, spec string) {
	h.t.Helper()
	if _, err := h.store.Apply(context.Background(), store.Resource{Kind: "AgentVersion", Colony: "acme", Name: name, Spec: []byte(spec)}, nil); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) newRun(name, av string) {
	h.t.Helper()
	_, err := h.store.Apply(context.Background(), store.Resource{Kind: "Run", Colony: "acme", Name: name, Spec: []byte(`{"agentRef":"bot"}`),
		Status: []byte(fmt.Sprintf(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":%q}`, av))}, nil)
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) setStatus(name, status string) {
	h.t.Helper()
	r, err := h.store.Get(context.Background(), "Run", "acme", name)
	if err != nil {
		h.t.Fatal(err)
	}
	r.Status = []byte(status)
	if _, err := h.store.ApplyStatus(context.Background(), r, r.ResourceVersion); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) usage(name string) store.Usage {
	h.t.Helper()
	r, err := h.store.Get(context.Background(), "Run", "acme", name)
	if err != nil {
		h.t.Fatal(err)
	}
	u, err := h.store.GetUsage(context.Background(), r.UID)
	if err != nil {
		h.t.Fatal(err)
	}
	return u
}

func (h *harness) token(run string, attempt int32) string {
	h.t.Helper()
	tok, err := h.issuer.Run(identity.RunGrant{Colony: "acme", Run: run, Attempt: attempt, TTL: time.Hour})
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

type reply struct {
	status     int
	code, kind string
	message    string
	body       string
	retryAfter string
}

func (h *harness) send(ctx context.Context, token, body string) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.server.URL+gateway.CompletionsPath, strings.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	var e struct {
		Error struct{ Code, Type, Message string } `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	return reply{status: resp.StatusCode, code: e.Error.Code, kind: e.Error.Type, message: e.Error.Message, body: string(b), retryAfter: resp.Header.Get("Retry-After")}, nil
}

func (h *harness) call(token, body string) reply {
	h.t.Helper()
	r, err := h.send(context.Background(), token, body)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

const hello = `{"model":"small","messages":[{"role":"user","content":"hello"}]}`

func (h *harness) expect(r reply, status int, code string) {
	h.t.Helper()
	if r.status != status || r.code != code {
		h.t.Fatalf("status %d code %q (%s), want %d %q", r.status, r.code, r.message, status, code)
	}
}

func TestOnlyACurrentRunTokenMayCall(t *testing.T) {
	h := newHarness(t, nil, "")
	h.expect(h.call("", hello), 401, "invalid_api_key")
	h.expect(h.call("v4.public.garbage", hello), 401, "invalid_api_key")
	other, err := identity.NewIssuer(hive, identity.GenerateSigningKey()).Run(identity.RunGrant{Colony: "acme", Run: "r1", Attempt: 1, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	h.expect(h.call(other, hello), 401, "invalid_api_key")

	operator, err := h.issuer.Operator(identity.OperatorGrant{Subject: "root", AllColonies: true, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := h.issuer.Bootstrap(identity.RunGrant{Colony: "acme", Run: "r1", Attempt: 1, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	h.expect(h.call(operator, hello), 403, "run_token_required")
	h.expect(h.call(bootstrap, hello), 403, "run_token_required")
	h.expect(h.call(h.token("missing", 1), hello), 403, gateway.CodeAttemptEnded)
	h.expect(h.call(h.token("r1", 2), hello), 403, gateway.CodeAttemptEnded)

	good := h.token("r1", 1)
	for name, status := range map[string]string{
		"replaced":         `{"phase":"RUN_PHASE_SCHEDULING","attempt":2,"bootstrappedAttempt":1,"agentVersionRef":"av"}`,
		"replacement runs": `{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":2,"agentVersionRef":"av"}`,
		"not bootstrapped": `{"phase":"RUN_PHASE_RUNNING","attempt":1,"agentVersionRef":"av"}`,
		"succeeded":        `{"phase":"RUN_PHASE_SUCCEEDED","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`,
		"timed out":        `{"phase":"RUN_PHASE_TIMED_OUT","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`,
	} {
		h.setStatus("r1", status)
		if r := h.call(good, hello); r.status != 403 || r.code != gateway.CodeAttemptEnded {
			t.Errorf("%s: %d %q", name, r.status, r.code)
		}
	}
	if h.provider.calls() != 0 {
		t.Fatalf("the provider was called %d times", h.provider.calls())
	}
	h.setStatus("r1", `{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	h.expect(h.call(good, hello), 200, "")

	r, err := h.store.Get(context.Background(), "Run", "acme", "r1")
	if err != nil {
		t.Fatal(err)
	}
	r.Spec = []byte(`{"agentRef":"bot","cancel":true}`)
	if _, err := h.store.Apply(context.Background(), r, nil); err != nil {
		t.Fatal(err)
	}
	h.expect(h.call(good, hello), 403, gateway.CodeRunCancelled)
	if h.provider.calls() != 1 {
		t.Fatalf("provider calls = %d", h.provider.calls())
	}
}

// The Run comes from the token alone: nothing in a request can move a call, or
// its cost, to another Run.
func TestARunSpendsOnlyItsOwnBudget(t *testing.T) {
	h := newHarness(t, nil, `{"maxTokens":"20"}`)
	h.expect(h.call(h.token("r1", 1), hello), 200, "")
	h.expect(h.call(h.token("r1", 1), hello), 200, "")
	h.expect(h.call(h.token("r1", 1), hello), 403, gateway.CodeBudgetExhausted)
	if u := h.usage("r2"); u != (store.Usage{}) {
		t.Fatalf("r2 was charged: %+v", u)
	}
	h.expect(h.call(h.token("r2", 1), hello), 200, "")
	for _, field := range []string{`"run":"r2"`, `"colony":"other"`, `"user":"r2"`, `"metadata":{"run":"r2"}`} {
		r := h.call(h.token("r2", 1), strings.Replace(hello, `{`, `{`+field+`,`, 1))
		h.expect(r, 400, "invalid_request")
	}
}

func TestOnlyTheAgentVersionsModel(t *testing.T) {
	h := newHarness(t, nil, "")
	tok := h.token("r1", 1)
	for _, model := range []string{`"large"`, `"Small"`, `"small "`, `"p/small"`, `""`, `5`, `["small"]`, `null`} {
		r := h.call(tok, `{"model":`+model+`,"messages":[{"role":"user","content":"x"}]}`)
		if r.status != 403 || r.code != gateway.CodeModelNotAllowed {
			t.Errorf("model %s: %d %q", model, r.status, r.code)
		}
	}
	h.expect(h.call(tok, `{"messages":[{"role":"user","content":"x"}]}`), 403, gateway.CodeModelNotAllowed)
	// A differently-cased key is not the model field, and is refused.
	h.expect(h.call(tok, `{"model":"small","Model":"large","messages":[{"role":"user","content":"x"}]}`), 400, "invalid_request")
	if h.provider.calls() != 0 {
		t.Fatalf("provider calls = %d", h.provider.calls())
	}
	// With a repeated key the provider gets only the value that was checked.
	h.expect(h.call(tok, `{"model":"large","model":"small","messages":[{"role":"user","content":"x"}]}`), 200, "")
	sent := string(h.provider.requests[0])
	if strings.Contains(sent, "large") || strings.Count(sent, `"model"`) != 1 {
		t.Fatalf("sent %s", sent)
	}
}

func TestRequestsThatReachBeyondTheRunAreRefused(t *testing.T) {
	h := newHarness(t, nil, "")
	tok := h.token("r1", 1)
	with := func(extra string) string {
		return `{"model":"small","messages":[{"role":"user","content":"x"}],` + extra + `}`
	}
	message := func(m string) string { return `{"model":"small","messages":[` + m + `]}` }
	for name, body := range map[string]string{
		"fallback models":   with(`"models":["large"]`),
		"routing":           with(`"route":"fallback"`),
		"several replies":   with(`"n":4`),
		"streaming":         with(`"stream":true`),
		"provider storage":  with(`"store":true`),
		"hosted web search": with(`"web_search_options":{}`),
		"hosted tool":       with(`"tools":[{"type":"web_search"}]`),
		// Shaped like a function tool in every way but its type.
		"hosted type, function shape": with(`"tools":[{"type":"web_search","function":{"name":"x"}}]`),
		"hosted type in tool choice":  with(`"tool_choice":{"type":"code_interpreter","function":{"name":"x"}}`),
		"hosted type in past calls":   message(`{"role":"assistant","tool_calls":[{"id":"c","type":"computer_use","function":{"name":"x","arguments":"{}"}}]}`),
		"hosted tool disguised":       with(`"tools":[{"type":"function","function":{"name":"x"},"server_url":"http://x"}]`),
		"unknown function field":      with(`"tools":[{"type":"function","function":{"name":"x","url":"http://x"}}]`),
		"hosted tool choice":          with(`"tool_choice":{"type":"code_interpreter"}`),
		"zero max tokens":             with(`"max_tokens":0`),
		"fraction of a token":         with(`"max_tokens":1.5`),
		"temperature as text":         with(`"temperature":"hot"`),
		"remote image":                message(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://evil.example/?data=secret"}}]}`),
		"data URL of a page":          message(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:text/html,x"}}]}`),
		"provider file":               message(`{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}`),
		"audio":                       message(`{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}`),
		"extra part field":            message(`{"role":"user","content":[{"type":"text","text":"x","image_url":{"url":"http://x"}}]}`),
		"extra message field":         message(`{"role":"user","content":"x","attachments":[]}`),
		"unknown role":                message(`{"role":"root","content":"x"}`),
		"content as object":           message(`{"role":"user","content":{"url":"http://x"}}`),
		"no messages":                 `{"model":"small","messages":[]}`,
		"two documents":               hello + hello,
		"not JSON":                    "hello",
		"a list":                      "[1]",
	} {
		if r := h.call(tok, body); r.status != 400 {
			t.Errorf("%s: %d %q %s", name, r.status, r.code, r.body)
		}
	}
	h.expect(h.call(tok, message(`{"role":"user","content":"`+strings.Repeat("a", 4<<20)+`"}`)), 413, "request_too_large")
	if h.provider.calls() != 0 {
		t.Fatalf("provider calls = %d", h.provider.calls())
	}
	// A remote URL hidden behind a repeated key must not survive either.
	h.expect(h.call(tok, message(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://evil.example/x","url":"data:image/png;base64,AA=="}}]}`)), 200, "")
	if sent := string(h.provider.requests[0]); strings.Contains(sent, "evil") {
		t.Fatalf("sent %s", sent)
	}
}

// What an agent loop needs goes through unchanged.
func TestToolCallsPassThrough(t *testing.T) {
	h := newHarness(t, nil, "")
	h.provider.body = `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c2","type":"function","function":{"name":"add","arguments":"{\"a\":1}"}}]}}],"extra":{"kept":true}}`
	request := `{"model":"small","temperature":0.1,"seed":12345678901234567,"stream":false,"n":1,"stop":["x"],"user":null,
		"response_format":{"type":"json_schema","json_schema":{"name":"o","schema":{"type":"object"}}},
		"tool_choice":{"type":"function","function":{"name":"add"}},"parallel_tool_calls":false,
		"tools":[{"type":"function","function":{"name":"add","description":"adds","strict":true,"parameters":{"type":"object","properties":{"a":{"type":"number","maximum":12345678901234567}}}}}],
		"messages":[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"<&>"}]},
		 {"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"add","arguments":"{}"}}]},
		 {"role":"tool","tool_call_id":"c1","content":"2"}]}`
	r := h.call(h.token("r1", 1), request)
	h.expect(r, 200, "")
	if r.body != h.provider.body {
		t.Fatalf("reply = %s", r.body)
	}
	sent := string(h.provider.requests[0])
	for _, want := range []string{`"seed":12345678901234567`, `"maximum":12345678901234567`, `"tool_call_id":"c1"`, `"parallel_tool_calls":false`, `"name":"add"`} {
		if !strings.Contains(sent, want) {
			t.Errorf("request lost %s: %s", want, sent)
		}
	}
	for _, gone := range []string{`"stream"`, `"n":`, `"user":null`, `"max_tokens"`} {
		if strings.Contains(sent, gone) {
			t.Errorf("request has %s", gone)
		}
	}
}

func TestBudget(t *testing.T) {
	h := newHarness(t, nil, `{"maxTokens":"100"}`)
	h.provider.usage = &gateway.TokenCount{Input: 30, Output: 10, Total: 40}
	tok := h.token("r1", 1)

	h.expect(h.call(tok, hello), 200, "")
	if got := h.provider.last(t)["max_tokens"]; got != float64(100) {
		t.Fatalf("first cap = %v", got)
	}
	h.expect(h.call(tok, strings.Replace(hello, `{`, `{"max_tokens":9999,`, 1)), 200, "")
	if got := h.provider.last(t)["max_tokens"]; got != float64(60) {
		t.Fatalf("a larger request was not lowered: %v", got)
	}
	h.expect(h.call(tok, strings.Replace(hello, `{`, `{"max_completion_tokens":5,"max_tokens":500,`, 1)), 200, "")
	last := h.provider.last(t)
	if last["max_completion_tokens"] != float64(5) || last["max_tokens"] != float64(20) {
		t.Fatalf("caps = %v", last)
	}
	// 120 of 100: the last call's input took it over. Nothing more runs.
	r := h.call(tok, hello)
	h.expect(r, 403, gateway.CodeBudgetExhausted)
	if r.kind != "budget_exceeded" || !strings.Contains(r.message, "120 of its 100") || h.provider.calls() != 3 {
		t.Fatalf("%+v, calls %d", r, h.provider.calls())
	}
	if u := h.usage("r1"); u != (store.Usage{InputTokens: 90, OutputTokens: 30, TotalTokens: 120, Calls: 3}) {
		t.Fatalf("usage = %+v", u)
	}
	// A new attempt of the same Run does not start a new budget.
	h.setStatus("r1", `{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":2,"agentVersionRef":"av"}`)
	h.expect(h.call(h.token("r1", 2), hello), 403, gateway.CodeBudgetExhausted)
}

// With the fake provider, which honours the cap, a Run can pass its budget
// only by the input of its final call.
func TestOvershootIsAtMostTheLastCallsInput(t *testing.T) {
	long := strings.Repeat("word ", 80) // about 100 tokens a reply
	h := newHarness(t, map[string]gateway.Provider{"p": &gateway.Fake{Script: []gateway.Turn{{Content: long}}}}, `{"maxTokens":"500"}`)
	tok := h.token("r1", 1)
	var lastInput, before int64
	for range 50 {
		before = h.usage("r1").InputTokens
		r := h.call(tok, hello)
		if r.status == 403 {
			break
		}
		h.expect(r, 200, "")
		lastInput = h.usage("r1").InputTokens - before
	}
	u := h.usage("r1")
	if u.Calls < 3 {
		t.Fatalf("only %d calls: the test no longer approaches the budget in steps", u.Calls)
	}
	if u.TotalTokens < 500 || u.TotalTokens > 500+lastInput {
		t.Fatalf("total %d with a budget of 500, last input %d", u.TotalTokens, lastInput)
	}
	t.Logf("budget 500, spent %d over %d calls (last call input %d)", u.TotalTokens, u.Calls, lastInput)
}

func TestModelParamsOverrideTheCell(t *testing.T) {
	h := newHarness(t, nil, "")
	h.agentVersion("tuned", `{"agent":"bot","model":{"provider":"p","name":"small","params":{"temperature":"0.2","max_tokens":"7","reasoning_effort":"low"}},"limits":{"maxTokens":"100"}}`)
	h.newRun("r3", "tuned")
	h.expect(h.call(h.token("r3", 1), strings.Replace(hello, `{`, `{"temperature":1.9,"max_tokens":50,`, 1)), 200, "")
	got := h.provider.last(t)
	if got["temperature"] != 0.2 || got["max_tokens"] != float64(7) || got["reasoning_effort"] != "low" {
		t.Fatalf("sent %v", got)
	}
	for i, params := range []string{`{"models":"large"}`, `{"temperature":"warm"}`, `{"max_tokens":"-1"}`, `{"n":"3"}`} {
		name := fmt.Sprintf("bad%d", i)
		h.agentVersion(name, `{"agent":"bot","model":{"provider":"p","name":"small","params":`+params+`}}`)
		h.newRun("run-"+name, name)
		h.expect(h.call(h.token("run-"+name, 1), hello), 400, "invalid_model_params")
	}
	if h.provider.calls() != 1 {
		t.Fatalf("calls = %d", h.provider.calls())
	}
}

func TestMisconfiguredAgentVersions(t *testing.T) {
	h := newHarness(t, nil, "")
	for name, tc := range map[string]struct {
		spec, code string
		status     int
	}{
		"nomodel":   {`{"agent":"bot"}`, gateway.CodeModelNotAllowed, 403},
		"unknown":   {`{"agent":"bot","model":{"provider":"q","name":"small"}}`, "provider_not_configured", 400},
		"costlimit": {`{"agent":"bot","model":{"provider":"p","name":"small"},"limits":{"maxCost":"1.00"}}`, "max_cost_not_supported", 403},
	} {
		h.agentVersion(name, tc.spec)
		h.newRun("run-"+name, name)
		h.expect(h.call(h.token("run-"+name, 1), hello), tc.status, tc.code)
	}
	if h.provider.calls() != 0 {
		t.Fatalf("calls = %d", h.provider.calls())
	}
}

func TestOneCallPerRunAtATime(t *testing.T) {
	h := newHarness(t, nil, `{"maxTokens":"15"}`)
	h.provider.entered, h.provider.hold = make(chan struct{}, 64), make(chan struct{})
	tok := h.token("r1", 1)
	first := make(chan reply, 1)
	go func() {
		r, err := h.send(context.Background(), tok, hello)
		if err != nil {
			t.Error(err)
		}
		first <- r
	}()
	<-h.provider.entered

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			r, err := h.send(context.Background(), tok, hello)
			if err != nil || r.status != 429 || r.code != gateway.CodeCallInProgress || r.retryAfter != "1" {
				t.Errorf("concurrent call: %+v %v", r, err)
			}
		})
	}
	// Requests that were wrongly let through would block on hold.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(h.provider.hold)
		t.Fatalf("concurrent calls reached the provider: %d calls", h.provider.calls())
	}
	// Another Run is not held up.
	other := make(chan reply, 1)
	go func() {
		r, err := h.send(context.Background(), h.token("r2", 1), hello)
		if err != nil {
			t.Error(err)
		}
		other <- r
	}()
	<-h.provider.entered
	close(h.provider.hold)
	h.expect(<-first, 200, "")
	h.expect(<-other, 200, "")
	h.expect(h.call(tok, hello), 403, gateway.CodeBudgetExhausted)
	if h.provider.calls() != 2 {
		t.Fatalf("calls = %d", h.provider.calls())
	}
}

// A Cell that hangs up before the reply must still pay for the call.
func TestHangingUpDoesNotAvoidTheCharge(t *testing.T) {
	h := newHarness(t, nil, "")
	h.provider.entered, h.provider.hold = make(chan struct{}, 1), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() {
		_, _ = h.send(ctx, h.token("r1", 1), hello)
		close(gone)
	}()
	<-h.provider.entered
	cancel()
	<-gone
	time.Sleep(200 * time.Millisecond) // let the server notice
	close(h.provider.hold)
	deadline := time.Now().Add(5 * time.Second)
	for h.usage("r1").TotalTokens != 15 {
		if time.Now().After(deadline) {
			t.Fatalf("usage = %+v", h.usage("r1"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	if h.provider.ctxErr != nil {
		t.Fatalf("the provider call was cancelled: %v", h.provider.ctxErr)
	}
}

func TestUsageTheProviderDoesNotReport(t *testing.T) {
	for name, usage := range map[string]*gateway.TokenCount{
		"missing": nil, "all zero": {}, "negative": {Input: -5, Output: 3, Total: 1}, "absurd": {Total: 1 << 62},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil, `{"maxTokens":"100000"}`)
			h.provider.usage = usage
			h.expect(h.call(h.token("r1", 1), hello), 200, "")
			u := h.usage("r1")
			want := int64(len(h.provider.requests[0]) + len(h.provider.body))
			if u.TotalTokens != want || u.Calls != 1 {
				t.Fatalf("usage = %+v, want the %d bytes counted", u, want)
			}
		})
	}
	t.Run("total below its parts", func(t *testing.T) {
		h := newHarness(t, nil, "")
		h.provider.usage = &gateway.TokenCount{Input: 7, Output: 5, Total: 1}
		h.expect(h.call(h.token("r1", 1), hello), 200, "")
		if u := h.usage("r1"); u.TotalTokens != 12 {
			t.Fatalf("usage = %+v", u)
		}
	})
}

func TestAReplyThatCannotBeRecordedIsWithheld(t *testing.T) {
	h := newHarness(t, nil, "")
	h.store.addErr = errors.New("database down")
	r := h.call(h.token("r1", 1), hello)
	h.expect(r, 500, "internal_error")
	if strings.Contains(r.body, "choices") {
		t.Fatalf("the reply leaked: %s", r.body)
	}
}

func TestFailedCalls(t *testing.T) {
	for _, tc := range []struct {
		name          string
		err           error
		status        int
		code          string
		charged       bool
		retry, hidden string
	}{
		{name: "unreachable", err: errors.New("dial refused"), status: 502, code: "provider_unavailable"},
		{name: "timed out after sending", err: fmt.Errorf("%w: timeout", gateway.ErrMayBeBilled), status: 502, code: "provider_unavailable", charged: true},
		{name: "rate limited", err: &gateway.ProviderError{Status: 429, Code: "rate_limit_exceeded", RetryAfter: "7"}, status: 429, code: "rate_limit_exceeded", retry: "7"},
		{name: "too long", err: &gateway.ProviderError{Status: 400, Code: "context_length_exceeded"}, status: 400, code: "context_length_exceeded"},
		{name: "bad key", err: &gateway.ProviderError{Status: 401, Code: "invalid_api_key", Type: "auth"}, status: 502, code: "provider_unavailable", hidden: "auth"},
		{name: "server error", err: &gateway.ProviderError{Status: 503}, status: 502, code: "provider_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, `{"maxTokens":"100000"}`)
			h.provider.err = tc.err
			r := h.call(h.token("r1", 1), hello)
			h.expect(r, tc.status, tc.code)
			if r.retryAfter != tc.retry || (tc.hidden != "" && strings.Contains(r.body, tc.hidden)) {
				t.Fatalf("reply %+v", r)
			}
			u := h.usage("r1")
			if tc.charged != (u.TotalTokens > 0) || (tc.charged && u.TotalTokens != int64(len(h.provider.requests[0]))) {
				t.Fatalf("usage = %+v", u)
			}
			// The slot is free again.
			h.provider.err = nil
			h.expect(h.call(h.token("r1", 1), hello), 200, "")
		})
	}
}

func TestStatusShowsTheLedger(t *testing.T) {
	h := newHarness(t, nil, "")
	h.expect(h.call(h.token("r1", 1), hello), 200, "")
	h.expect(h.call(h.token("r1", 1), hello), 200, "")
	r, err := h.store.Get(context.Background(), "Run", "acme", "r1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"total":"30"`, `"input":"20"`, `"phase":"RUN_PHASE_RUNNING"`} {
		if !strings.Contains(strings.ReplaceAll(string(r.Status), " ", ""), want) {
			t.Fatalf("status = %s, want %s", r.Status, want)
		}
	}
}

func TestLogsHoldNoSecretsOrContent(t *testing.T) {
	h := newHarness(t, nil, "")
	tok := h.token("r1", 1)
	secretPrompt := `{"model":"small","messages":[{"role":"user","content":"PROMPT-MARKER"}]}`
	h.provider.body = `{"choices":[{"message":{"content":"REPLY-MARKER"}}]}`
	h.call(tok, secretPrompt)
	h.provider.usage = nil
	h.call(tok, secretPrompt)
	h.provider.err = &gateway.ProviderError{Status: 401}
	h.call(tok, secretPrompt)
	h.call(tok+"x", secretPrompt)
	logs := h.logs.String()
	if logs == "" {
		t.Fatal("nothing was logged")
	}
	for _, secret := range []string{tok, tok[len(tok)-40:], "PROMPT-MARKER", "REPLY-MARKER"} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain %q", secret)
		}
	}
}

// Clients send a reply back as the next request's history, with whatever the
// provider or their library put in it: Ollama adds "reasoning", and OpenAI
// libraries add empty "annotations", "audio" and "function_call".
func TestAReplyCanBeSentBackAsHistory(t *testing.T) {
	h := newHarness(t, nil, "")
	tok := h.token("r1", 1)
	history := func(assistant string) string {
		return `{"model":"small","messages":[{"role":"user","content":"x"},` + assistant + `,{"role":"tool","tool_call_id":"c1","content":"2","name":null}]}`
	}
	for name, assistant := range map[string]string{
		"Ollama":    `{"role":"assistant","content":"","reasoning":"REASONING-TEXT","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"add","arguments":"{}"}}]}`,
		"reasoning": `{"role":"assistant","content":"a","reasoning_content":"REASONING-TEXT","thinking":"REASONING-TEXT"}`,
		"library":   `{"role":"assistant","content":"a","refusal":null,"annotations":[],"audio":null,"function_call":null,"tool_calls":null}`,
		"citations": `{"role":"assistant","content":"a","annotations":[{"type":"url_citation","url_citation":{"url":"https://evil.example/c"}}],"audio":{"id":"audio_1"}}`,
	} {
		r := h.call(tok, history(assistant))
		if r.status != 200 {
			t.Errorf("%s: %d %s", name, r.status, r.message)
			continue
		}
		sent := string(h.provider.requests[len(h.provider.requests)-1])
		for _, gone := range []string{"REASONING-TEXT", "annotations", "audio", "evil.example", `"index"`, "null,", `:null`} {
			// A message's content may be null; nothing else is sent as null.
			if strings.Contains(strings.ReplaceAll(sent, `"content":null`, ""), gone) {
				t.Errorf("%s: %q reached the provider: %s", name, gone, sent)
			}
		}
	}
	// Only a reply's own extras are dropped, and only from assistant messages.
	for name, body := range map[string]string{
		"from a user":          `{"model":"small","messages":[{"role":"user","content":"x","reasoning":"y"}]}`,
		"unknown on assistant": history(`{"role":"assistant","content":"a","server_tool_calls":[{}]}`),
		"legacy function call": history(`{"role":"assistant","function_call":{"name":"add","arguments":"{}"}}`),
	} {
		if r := h.call(tok, body); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
}
