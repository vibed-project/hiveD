package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// allProcedures lists every RPC in the hiveD proto package, read from the
// registered descriptors so that a new RPC shows up without editing a test.
func allProcedures() []string {
	var out []string
	protoregistry.GlobalFiles.RangeFiles(func(f protoreflect.FileDescriptor) bool {
		if f.Package() != "hived.v1alpha1" {
			return true
		}
		for i := range f.Services().Len() {
			s := f.Services().Get(i)
			for j := range s.Methods().Len() {
				out = append(out, "/"+string(s.FullName())+"/"+string(s.Methods().Get(j).Name()))
			}
		}
		return true
	})
	slices.Sort(out)
	return out
}

// TestAuthorizationTable states the whole policy independently of the rules
// map. A new RPC fails here until someone decides who may call it.
func TestAuthorizationTable(t *testing.T) {
	want := map[identity.Kind][]string{
		identity.KindBootstrap: {"DroneService/Bootstrap"},
		identity.KindRun: {
			"DroneService/Heartbeat", "DroneService/Finish",
			"ToolBrokerService/ListRunTools", "ToolBrokerService/CallTool",
			"EventService/Append",
		},
		identity.KindOperator: {
			"ColonyService/Apply", "ColonyService/Get", "ColonyService/List", "ColonyService/Watch",
			"AgentService/Apply", "AgentService/Get", "AgentService/List", "AgentService/Watch",
			"AgentVersionService/Apply", "AgentVersionService/Get", "AgentVersionService/List", "AgentVersionService/Watch",
			"RunService/Apply", "RunService/Get", "RunService/List", "RunService/Watch", "RunService/Logs",
			"ToolService/Apply", "ToolService/Get", "ToolService/List", "ToolService/Watch",
			"PolicyService/Apply", "PolicyService/Get", "PolicyService/List", "PolicyService/Watch",
			"ApprovalService/Get", "ApprovalService/List", "ApprovalService/Decide",
			"EventService/List", "EventService/Watch",
		},
		identity.Kind(""):      nil,
		identity.Kind("admin"): nil,
	}
	procedures := allProcedures()
	if len(procedures) == 0 {
		t.Fatal("found no procedures")
	}
	covered := map[string]bool{}
	for kind, allowed := range want {
		for _, procedure := range procedures {
			short := strings.TrimPrefix(procedure, "/hived.v1alpha1.")
			shouldAllow := slices.Contains(allowed, short)
			covered[short] = covered[short] || shouldAllow
			_, err := authorizeKind(identity.Principal{Kind: kind}, procedure)
			if (err == nil) != shouldAllow {
				t.Errorf("kind %q calling %s: err = %v, want allowed = %v", kind, short, err, shouldAllow)
			}
		}
	}
	for _, procedure := range procedures {
		if _, ok := rules[procedure]; !ok {
			t.Errorf("no rule for %s", procedure)
		}
		if !covered[strings.TrimPrefix(procedure, "/hived.v1alpha1.")] {
			t.Errorf("%s is not listed for any kind in this test", procedure)
		}
	}
	if len(rules) != len(procedures) {
		t.Errorf("%d rules for %d procedures: a rule is stale", len(rules), len(procedures))
	}
	// Every procedure a Cell may call needs a way to bind it to the Cell's Run.
	for procedure, r := range rules {
		cell := slices.ContainsFunc(r.kinds, isCellKind)
		if cell != (r.own != nil) {
			t.Errorf("%s: cell callable = %v but has Run binding = %v", procedure, cell, r.own != nil)
		}
	}
}

func TestAuthorize_UnknownProcedureIsDeniedEvenForDev(t *testing.T) {
	err := authorizeUnary(identity.Principal{Kind: identity.KindInsecureDev}, "/hived.v1alpha1.New/Thing", nil)
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
}

func TestAuthorize_CellCredentialIsBoundToItsRunAndAttempt(t *testing.T) {
	type target struct {
		colony, run string
		attempt     int32
	}
	messages := map[string]func(target) any{
		v1alpha1connect.DroneServiceBootstrapProcedure: func(x target) any {
			return &v1alpha1.BootstrapRequest{Colony: x.colony, Run: x.run, Attempt: x.attempt}
		},
		v1alpha1connect.DroneServiceHeartbeatProcedure: func(x target) any {
			return &v1alpha1.HeartbeatRequest{Colony: x.colony, Run: x.run, Attempt: x.attempt}
		},
		v1alpha1connect.DroneServiceFinishProcedure: func(x target) any {
			return &v1alpha1.FinishRequest{Colony: x.colony, Run: x.run, Attempt: x.attempt}
		},
		v1alpha1connect.ToolBrokerServiceCallToolProcedure: func(x target) any {
			return &v1alpha1.CallToolRequest{Colony: x.colony, Run: x.run, Attempt: x.attempt}
		},
		v1alpha1connect.ToolBrokerServiceListRunToolsProcedure: func(x target) any {
			return &v1alpha1.ListRunToolsRequest{Colony: x.colony, Run: x.run}
		},
		v1alpha1connect.EventServiceAppendProcedure: func(x target) any {
			payload, err := structpb.NewStruct(map[string]any{"attempt": x.attempt})
			if err != nil {
				t.Fatal(err)
			}
			return &v1alpha1.AppendEventRequest{Object: &v1alpha1.Event{
				Colony: x.colony, Run: x.run, Type: "RunStarted", Payload: payload,
			}}
		},
	}
	own := target{"acme", "run-1", 2}
	for procedure, build := range messages {
		kind := identity.KindRun
		if procedure == v1alpha1connect.DroneServiceBootstrapProcedure {
			kind = identity.KindBootstrap
		}
		p := identity.Principal{Kind: kind, Subject: "run-1", Colony: "acme", Run: "run-1", Attempt: 2}
		if err := authorizeUnary(p, procedure, build(own)); err != nil {
			t.Errorf("%s on own Run: %v", procedure, err)
		}
		others := map[string]target{
			"other run":     {"acme", "run-2", 2},
			"other colony":  {"other", "run-1", 2},
			"empty colony":  {"", "run-1", 2},
			"empty run":     {"acme", "", 2},
			"stale attempt": {"acme", "run-1", 1},
		}
		for name, x := range others {
			if name == "stale attempt" && procedure == v1alpha1connect.ToolBrokerServiceListRunToolsProcedure {
				continue // the message carries no attempt
			}
			if err := authorizeUnary(p, procedure, build(x)); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("%s, %s: err = %v, want PermissionDenied", procedure, name, err)
			}
		}
	}
}

// TestHandler_RealTokens drives the mounted handler over HTTP, so it covers
// header parsing, verification, authorization and colony scoping together.
func TestHandler_RealTokens(t *testing.T) {
	s := twoColonies(t)
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier("test", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	issuer := identity.NewIssuer("test", key)
	srv := httptest.NewServer(NewHandler(s, store.NewMemoryStore(), verifier,
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil))
	defer srv.Close()

	operator, err := issuer.Operator(identity.OperatorGrant{Subject: "alice", Colony: "acme", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	hiveOp, err := issuer.Operator(identity.OperatorGrant{Subject: "root", AllColonies: true, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// run-1 has a running first attempt, which is what its Drone's Events need.
	r, err := s.Get(context.Background(), "Run", "acme", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	r.Status = []byte(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1}`)
	if _, err := s.ApplyStatus(context.Background(), r, r.ResourceVersion); err != nil {
		t.Fatal(err)
	}
	runTok, err := issuer.Run(identity.RunGrant{Colony: "acme", Run: "run-1", Attempt: 1, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	withAuth := func(h http.Header, value string) {
		if value != "" {
			h.Set("Authorization", value)
		}
	}
	applyTool := func(auth, colony string) error {
		req := connect.NewRequest(&v1alpha1.ApplyToolRequest{Object: &v1alpha1.Tool{
			Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: "added"},
			Spec:     &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_MCP, Endpoint: "http://x/mcp"},
		}})
		withAuth(req.Header(), auth)
		_, err := v1alpha1connect.NewToolServiceClient(srv.Client(), srv.URL).Apply(ctx, req)
		return err
	}
	appendEvent := func(auth, run, typ string) error {
		req := connect.NewRequest(&v1alpha1.AppendEventRequest{Object: &v1alpha1.Event{Colony: "acme", Run: run, Type: typ}})
		withAuth(req.Header(), auth)
		_, err := v1alpha1connect.NewEventServiceClient(srv.Client(), srv.URL).Append(ctx, req)
		return err
	}
	watchRuns := func(auth string) error {
		watchCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		req := connect.NewRequest(&v1alpha1.WatchRunsRequest{Options: &v1alpha1.ListOptions{Colony: "acme"}})
		withAuth(req.Header(), auth)
		stream, err := v1alpha1connect.NewRunServiceClient(srv.Client(), srv.URL).Watch(watchCtx, req)
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
		}
		return stream.Err()
	}

	want := func(name string, err error, code connect.Code) {
		t.Helper()
		if code == 0 {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			return
		}
		if connect.CodeOf(err) != code {
			t.Errorf("%s: err = %v, want %v", name, err, code)
		}
	}

	want("no token", applyTool("", "acme"), connect.CodeUnauthenticated)
	want("garbage token", applyTool("Bearer nonsense", "acme"), connect.CodeUnauthenticated)
	want("token without Bearer scheme", applyTool(operator, "acme"), connect.CodeUnauthenticated)
	want("colony operator, own colony", applyTool("Bearer "+operator, "acme"), 0)
	want("lowercase scheme", applyTool("bearer "+operator, "acme"), 0)
	want("colony operator, other colony", applyTool("Bearer "+operator, "other"), connect.CodePermissionDenied)
	want("hive operator, other colony", applyTool("Bearer "+hiveOp, "other"), 0)
	want("hive operator must name a colony", applyTool("Bearer "+hiveOp, ""), connect.CodeInvalidArgument)
	want("run cannot register a tool", applyTool("Bearer "+runTok, "acme"), connect.CodePermissionDenied)

	want("run appends to itself", appendEvent("Bearer "+runTok, "run-1", "ModelCalled"), 0)
	want("run appends to another run", appendEvent("Bearer "+runTok, "run-2", "ModelCalled"), connect.CodePermissionDenied)
	want("run forges a Keeper event", appendEvent("Bearer "+runTok, "run-1", "CellLost"), connect.CodePermissionDenied)
	// The Tool Broker writes these, so a Cell cannot invent or hide tool calls.
	want("run forges a tool call", appendEvent("Bearer "+runTok, "run-1", "ToolCalled"), connect.CodePermissionDenied)
	want("operator cannot write events", appendEvent("Bearer "+operator, "run-1", "ModelCalled"), connect.CodePermissionDenied)

	want("run cannot watch", watchRuns("Bearer "+runTok), connect.CodePermissionDenied)
	want("unauthenticated watch", watchRuns(""), connect.CodeUnauthenticated)
	// An authorized watch runs until the deadline; the stream may then end
	// cleanly or report the deadline, depending on which side notices first.
	if err := watchRuns("Bearer " + operator); err != nil && connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Errorf("operator watch: %v", err)
	}

	resp, err := srv.Client().Get(srv.URL + KeysPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var keys struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&keys); err != nil {
		t.Fatal(err)
	}
	if len(keys.Keys) != 1 || keys.Keys[0]["kid"] != key.Public().ID || len(keys.Keys[0]) != 2 {
		t.Errorf("keys = %+v, want only the kid and public key", keys.Keys)
	}
}
