// Package brokertest runs the Tool Broker end to end: a real MCP server built
// with the official SDK, the Keeper's API with real tokens, and the real MCP
// client. It is shared by the unit tests, which use the in-memory store, and by
// the integration tests, which use Postgres. It is not imported by any binary.
package brokertest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/broker/mcpclient"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

type addIn struct {
	A int `json:"a"`
	B int `json:"b"`
}

type addOut struct {
	Sum int `json:"sum"`
}

// sdkServer is a real MCP server built with the official SDK. When cutAfter is
// set, a tools/call is executed and then the connection is dropped without an
// answer, as a server that crashes or loses its stream after doing the work
// would.
type sdkServer struct {
	*httptest.Server
	executed atomic.Int32
	cut      atomic.Bool
}

func newSDKServer(t *testing.T) *sdkServer {
	t.Helper()
	s := &sdkServer{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "calc", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add", Description: "Adds two numbers."},
		func(_ context.Context, _ *mcp.CallToolRequest, in addIn) (*mcp.CallToolResult, addOut, error) {
			s.executed.Add(1)
			return nil, addOut{Sum: in.A + in.B}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "secret", Description: "Not for every agent."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
			s.executed.Add(1)
			return nil, struct{}{}, nil
		})
	inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if r.Method == http.MethodPost && req.Method == "tools/call" && s.cut.Load() {
			inner.ServeHTTP(httptest.NewRecorder(), r) // the work is done
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// keeper is the Keeper's API with a Tool Broker and the real MCP client.
// Backing is the storage the Keeper runs on.
type Backing interface {
	store.ResourceStore
	store.EventStore
	store.ToolCallStore
	store.ApprovalStore
}

type keeper struct {
	url    string
	store  Backing
	token  string
	client v1alpha1connect.ToolBrokerServiceClient
}

func newKeeper(t *testing.T, tools *sdkServer, ms Backing) *keeper {
	t.Helper()
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier("h", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	token, err := identity.NewIssuer("h", key).Run(identity.RunGrant{Colony: "acme", Run: "r1", Attempt: 1, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := tools.URL + "/mcp"
	allow, err := broker.ParseAllowlist([]string{tools.URL})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := broker.New(broker.Config{Endpoints: allow, CallTimeout: 10 * time.Second}, ms, ms, ms, mcpclient.New("test"), log)
	srv := httptest.NewServer(api.NewHandler(ms, ms, verifier, log, nil, api.WithToolBroker(b)))
	t.Cleanup(srv.Close)

	apply := func(kind, name, spec, status string) {
		t.Helper()
		r := store.Resource{Kind: kind, Colony: "acme", Name: name, Spec: []byte(spec)}
		if status != "" {
			r.Status = []byte(status)
		}
		if _, err := ms.Apply(context.Background(), r, nil); err != nil {
			t.Fatal(err)
		}
	}
	apply("Tool", "calc", fmt.Sprintf(`{"type":"TOOL_TYPE_MCP","endpoint":%q}`, endpoint), "")
	apply("Tool", "spawn", `{"type":"TOOL_TYPE_BUILTIN","builtin":"spawn_run"}`, "")
	apply("Tool", "wait", `{"type":"TOOL_TYPE_BUILTIN","builtin":"wait_run"}`, "")
	apply("Tool", "helper", `{"type":"TOOL_TYPE_AGENT","agentRef":"helper"}`, "")
	apply("Agent", "helper", `{}`, "")
	apply("AgentVersion", "av", `{"agent":"bot","tools":[{"name":"calc","config":{"tools":"add"}},
		{"name":"spawn"},{"name":"wait"},{"name":"helper"}]}`, "")
	apply("Run", "r1", `{"agentRef":"bot"}`, `{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	return &keeper{url: srv.URL, store: ms, token: token, client: v1alpha1connect.NewToolBrokerServiceClient(srv.Client(), srv.URL)}
}

func (k *keeper) call(t *testing.T, step int64, id, name string, args map[string]any) (*v1alpha1.CallToolResponse, error) {
	t.Helper()
	s, err := structpb.NewStruct(args)
	if err != nil {
		t.Fatal(err)
	}
	req := connect.NewRequest(&v1alpha1.CallToolRequest{Colony: "acme", Run: "r1", Attempt: 1, Step: step, CallId: id, Name: name, Arguments: s})
	req.Header().Set("Authorization", "Bearer "+k.token)
	res, err := k.client.CallTool(context.Background(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func againstARealMCPServer(t *testing.T, ms Backing) {
	tools := newSDKServer(t)
	k := newKeeper(t, tools, ms)

	list := connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"})
	list.Header().Set("Authorization", "Bearer "+k.token)
	listed, err := k.client.ListRunTools(context.Background(), list)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range listed.Msg.Tools {
		names = append(names, d.Name)
		if d.Name == "calc__add" && (d.Description != "Adds two numbers." || d.InputSchema.AsMap()["type"] != "object") {
			t.Fatalf("calc__add = %v", d)
		}
	}
	if strings.Join(names, ",") != "calc__add,spawn,wait,helper" {
		t.Fatalf("tools = %v (the server also has \"secret\", which is not allowed)", names)
	}

	res, err := k.call(t, 1, "call_1", "calc__add", map[string]any{"a": 2, "b": 3})
	if err != nil || res.IsError || res.Replayed {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := res.Content.AsMap()["structuredContent"].(map[string]any)["sum"]; got != float64(5) {
		t.Fatalf("content = %v", res.Content.AsMap())
	}
	again, err := k.call(t, 1, "call_1", "calc__add", map[string]any{"a": 2, "b": 3})
	if err != nil || !again.Replayed {
		t.Fatalf("%+v, %v", again, err)
	}
	if n := tools.executed.Load(); n != 1 {
		t.Fatalf("the tool ran %d times, want 1", n)
	}

	// The server has "secret", but this AgentVersion does not allow it.
	if _, err := k.call(t, 2, "call_2", "calc__secret", nil); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("an undeclared tool: %v, want PermissionDenied", err)
	}
	if n := tools.executed.Load(); n != 1 {
		t.Fatalf("an undeclared tool ran: %d executions", n)
	}
}

// The server runs the call and then loses the connection. The Broker must
// report an unknown outcome and must not send the call again, whatever the
// Cell does next.
func aBrokenStreamAfterTheWorkIsDoneSendsOnce(t *testing.T, ms Backing) {
	tools := newSDKServer(t)
	k := newKeeper(t, tools, ms)
	tools.cut.Store(true)

	res, err := k.call(t, 1, "call_1", "calc__add", map[string]any{"a": 1, "b": 1})
	if err != nil || !res.IsError || res.Content.AsMap()["error"] != "outcome_unknown" {
		t.Fatalf("%+v, %v", res, err)
	}
	if !strings.Contains(res.Content.AsMap()["message"].(string), "will not be sent again") {
		t.Fatalf("message = %v", res.Content.AsMap()["message"])
	}
	// The Cell asks again, as a Drone does when it did not see the answer.
	for range 3 {
		again, err := k.call(t, 1, "call_1", "calc__add", map[string]any{"a": 1, "b": 1})
		if err != nil || !again.Replayed || again.Content.AsMap()["error"] != "outcome_unknown" {
			t.Fatalf("%+v, %v", again, err)
		}
	}
	time.Sleep(time.Second) // a late retry would show up here
	if n := tools.executed.Load(); n != 1 {
		t.Fatalf("the tool ran %d times, want exactly 1", n)
	}

	// If the model decides to call again, that is a new call.
	tools.cut.Store(false)
	fresh, err := k.call(t, 2, "call_2", "calc__add", map[string]any{"a": 1, "b": 1})
	if err != nil || fresh.IsError || fresh.Replayed {
		t.Fatalf("%+v, %v", fresh, err)
	}
	if n := tools.executed.Load(); n != 2 {
		t.Fatalf("the tool ran %d times, want 2", n)
	}
}

// A Run starts a child, waits for it, and cannot see or wait on anything else.
// The child is read back from the store, so this runs the label query and the
// create-if-absent write on whatever the storage is.
func aRunStartsAndWaitsForAChild(t *testing.T, ms Backing) {
	tools := newSDKServer(t)
	k := newKeeper(t, tools, ms)

	started, err := k.call(t, 1, "call_1", "spawn", map[string]any{"agent": "helper", "input": map[string]any{"goal": "x"}})
	if err != nil || started.IsError {
		t.Fatalf("%+v, %v", started, err)
	}
	child, _ := started.Content.AsMap()["run"].(string)
	again, err := k.call(t, 1, "call_1", "spawn", map[string]any{"agent": "helper", "input": map[string]any{"goal": "x"}})
	if err != nil || !again.Replayed || again.Content.AsMap()["run"] != child {
		t.Fatalf("%+v, %v", again, err)
	}
	listed, err := ms.List(context.Background(), "Run", store.ListOptions{
		Colony: "acme", LabelSelector: map[string]string{"hived.io/parent-run": "r1"},
	})
	if err != nil || len(listed.Items) != 1 || listed.Items[0].Name != child {
		t.Fatalf("children = %v, %v, want only %q", listed.Items, err, child)
	}

	// Nothing has finished the child yet.
	w, err := k.call(t, 2, "wait_1", "wait", map[string]any{"run": child, "timeout_seconds": 0})
	if err != nil || w.IsError || w.Content.AsMap()["done"] != false {
		t.Fatalf("%+v, %v", w, err)
	}
	r, err := ms.Get(context.Background(), "Run", "acme", child)
	if err != nil {
		t.Fatal(err)
	}
	r.Status = []byte(`{"phase":"RUN_PHASE_SUCCEEDED","result":{"answer":42}}`)
	if _, err := ms.ApplyStatus(context.Background(), r, r.ResourceVersion); err != nil {
		t.Fatal(err)
	}
	w, err = k.call(t, 3, "wait_2", "wait", map[string]any{"run": child})
	if err != nil || w.Content.AsMap()["done"] != true || w.Content.AsMap()["result"].(map[string]any)["answer"] != float64(42) {
		t.Fatalf("%+v, %v", w, err)
	}

	// The parent itself is not its own child.
	self, err := k.call(t, 4, "wait_3", "wait", map[string]any{"run": "r1"})
	if err != nil || !self.IsError || self.Content.AsMap()["error"] != "not_your_child" {
		t.Fatalf("%+v, %v", self, err)
	}
	if n := tools.executed.Load(); n != 0 {
		t.Fatalf("a tool server ran %d calls for local tools", n)
	}
}

// RunEndToEnd runs the end-to-end checks. newBacking returns empty storage for
// each one.
func RunEndToEnd(t *testing.T, newBacking func(t *testing.T) Backing) {
	t.Run("a real MCP server", func(t *testing.T) { againstARealMCPServer(t, newBacking(t)) })
	t.Run("a Run starts and waits for a child", func(t *testing.T) { aRunStartsAndWaitsForAChild(t, newBacking(t)) })
	t.Run("a broken stream after the work is done", func(t *testing.T) {
		aBrokenStreamAfterTheWorkIsDoneSendsOnce(t, newBacking(t))
	})
}
