package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/broker"
)

// fakeServer is a raw MCP server over streamable HTTP. It speaks the 2026-07-28
// protocol or, when legacy is set, only the older initialize handshake. It
// counts the tools/call requests it receives and treats each one as executed.
type fakeServer struct {
	legacy bool
	// onCall decides what happens to a tools/call after it was counted.
	onCall func(w http.ResponseWriter, r *http.Request, id json.RawMessage)

	calls    atomic.Int32
	requests atomic.Int32
	other    atomic.Int32 // requests to /other
	srv      *httptest.Server

	mu sync.Mutex
	// auth is the Authorization header of every request, and apiKey its
	// X-Api-Key.
	auth, apiKey []string
}

func (f *fakeServer) headers() (auth, apiKey []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auth...), append([]string(nil), f.apiKey...)
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func newFakeServer(t *testing.T, legacy bool, onCall func(http.ResponseWriter, *http.Request, json.RawMessage)) *fakeServer {
	t.Helper()
	f := &fakeServer{legacy: legacy, onCall: onCall}
	mux := http.NewServeMux()
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) { f.other.Add(1) })
	mux.HandleFunc("/mcp", f.serve)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) url() string { return f.srv.URL + "/mcp" }

func reply(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func replyError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.apiKey = append(f.apiKey, r.Header.Get("X-Api-Key"))
	f.mu.Unlock()
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "post only", http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "server/discover":
		if f.legacy {
			replyError(w, req.ID, -32601, "method not found")
			return
		}
		reply(w, req.ID, map[string]any{
			"resultType": "complete", "supportedVersions": []string{"2026-07-28", "2025-11-25"},
			"capabilities": map[string]any{"tools": map[string]any{}},
		})
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "s1")
		reply(w, req.ID, map[string]any{
			"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "fake", "version": "1"},
		})
	case "tools/list":
		reply(w, req.ID, map[string]any{"resultType": "complete", "tools": []map[string]any{{
			"name": "echo", "description": "Echoes.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		}}})
	case "tools/call":
		f.calls.Add(1)
		f.onCall(w, r, req.ID)
	default:
		replyError(w, req.ID, -32601, "method not found")
	}
}

func answer(w http.ResponseWriter, _ *http.Request, id json.RawMessage) {
	reply(w, id, map[string]any{"resultType": "complete", "content": []map[string]any{{"type": "text", "text": "hello"}}})
}

// cut closes the connection after the call was counted, as a server that
// executed the call and then lost the stream would.
func cut(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func newClient() *Client { return New("test") }

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

// eras runs a test against a 2026-07-28 server and a legacy one.
func eras(t *testing.T, run func(t *testing.T, legacy bool)) {
	t.Run("2026-07-28", func(t *testing.T) { run(t, false) })
	t.Run("legacy", func(t *testing.T) { run(t, true) })
}

func TestListToolsAndCall(t *testing.T) {
	eras(t, func(t *testing.T, legacy bool) {
		f := newFakeServer(t, legacy, answer)
		tools, err := newClient().ListTools(ctx(t), broker.Target{Endpoint: f.url()})
		if err != nil || len(tools) != 1 || tools[0].Name != "echo" || tools[0].InputSchema["type"] != "object" {
			t.Fatalf("ListTools = %+v, %v", tools, err)
		}
		res, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: f.url()}, "echo", map[string]any{"text": "hi"})
		if err != nil || res.IsError {
			t.Fatalf("CallTool = %+v, %v", res, err)
		}
		parts, _ := res.Content["content"].([]any)
		if len(parts) != 1 || parts[0].(map[string]any)["text"] != "hello" {
			t.Fatalf("content = %+v", res.Content)
		}
		if n := f.calls.Load(); n != 1 {
			t.Fatalf("server saw %d calls, want 1", n)
		}
	})
}

// The stream is cut after the server executed the call. The client must not
// send it again, and must say the outcome is unknown.
func TestCallToolBrokenStreamIsSentOnce(t *testing.T) {
	eras(t, func(t *testing.T, legacy bool) {
		f := newFakeServer(t, legacy, cut)
		_, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: f.url()}, "echo", map[string]any{"text": "hi"})
		if err == nil {
			t.Fatal("a call whose connection was cut returned no error")
		}
		if errors.Is(err, broker.ErrNotSent) {
			t.Fatalf("a call that was sent is reported as not sent: %v", err)
		}
		var rejected *broker.RejectedError
		if errors.As(err, &rejected) {
			t.Fatalf("a cut connection is reported as a rejection: %v", err)
		}
		// Give any retry time to arrive.
		time.Sleep(400 * time.Millisecond)
		if n := f.calls.Load(); n != 1 {
			t.Fatalf("server received %d tools/call requests, want exactly 1", n)
		}
	})
}

func TestCallToolServerErrorIsSentOnce(t *testing.T) {
	for name, onCall := range map[string]func(http.ResponseWriter, *http.Request, json.RawMessage){
		"500": func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
			http.Error(w, "boom", http.StatusInternalServerError)
		},
		"503": func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "busy", http.StatusServiceUnavailable)
		},
		// The SDK sends a request again after authorizing a 401 or 403, but
		// only if an OAuth handler is set, and the Broker sets none.
		"401": func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="http://127.0.0.1/x"`)
			http.Error(w, "no", http.StatusUnauthorized)
		},
		"403": func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
			http.Error(w, "no", http.StatusForbidden)
		},
		"empty 200": func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
		},
		"truncated body": func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "500")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0",`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			eras(t, func(t *testing.T, legacy bool) {
				f := newFakeServer(t, legacy, onCall)
				_, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: f.url()}, "echo", nil)
				if err == nil {
					t.Fatal("no error")
				}
				if errors.Is(err, broker.ErrNotSent) {
					t.Fatalf("a call that was sent is reported as not sent: %v", err)
				}
				time.Sleep(400 * time.Millisecond)
				if n := f.calls.Load(); n != 1 {
					t.Fatalf("server received %d tools/call requests, want exactly 1", n)
				}
			})
		})
	}
}

func TestCallToolDoesNotFollowRedirects(t *testing.T) {
	f := newFakeServer(t, false, nil)
	f.onCall = func(w http.ResponseWriter, r *http.Request, _ json.RawMessage) {
		http.Redirect(w, r, f.srv.URL+"/other", http.StatusTemporaryRedirect)
	}
	if _, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: f.url()}, "echo", nil); err == nil {
		t.Fatal("no error")
	}
	if f.calls.Load() != 1 || f.other.Load() != 0 {
		t.Fatalf("calls = %d, requests to the redirect target = %d, want 1 and 0", f.calls.Load(), f.other.Load())
	}
}

func TestCallToolTimeoutIsSentOnce(t *testing.T) {
	eras(t, func(t *testing.T, legacy bool) {
		release := make(chan struct{})
		f := newFakeServer(t, legacy, func(http.ResponseWriter, *http.Request, json.RawMessage) { <-release })
		// Registered after the server's own cleanup, so it runs first and
		// lets the blocked handler return before the server waits for it.
		t.Cleanup(func() { close(release) })
		c, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		defer cancel()
		_, err := newClient().CallTool(c, broker.Target{Endpoint: f.url()}, "echo", nil)
		if err == nil || errors.Is(err, broker.ErrNotSent) {
			t.Fatalf("err = %v, want a failure that is not ErrNotSent", err)
		}
		time.Sleep(500 * time.Millisecond)
		if n := f.calls.Load(); n != 1 {
			t.Fatalf("server received %d tools/call requests, want exactly 1", n)
		}
	})
}

func TestCallToolRPCErrorIsARejection(t *testing.T) {
	eras(t, func(t *testing.T, legacy bool) {
		f := newFakeServer(t, legacy, func(w http.ResponseWriter, _ *http.Request, id json.RawMessage) {
			replyError(w, id, -32602, "unknown tool")
		})
		_, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: f.url()}, "nope", nil)
		var rejected *broker.RejectedError
		if !errors.As(err, &rejected) || rejected.Code != -32602 {
			t.Fatalf("err = %v, want a RejectedError with code -32602", err)
		}
		if n := f.calls.Load(); n != 1 {
			t.Fatalf("server received %d tools/call requests, want 1", n)
		}
	})
}

func TestCallToolUnreachableServerIsNotSent(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL + "/mcp"
	srv.Close() // nothing listens there now
	_, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: url}, "echo", nil)
	if !errors.Is(err, broker.ErrNotSent) {
		t.Fatalf("err = %v, want ErrNotSent", err)
	}
}

// A server that asks for more input must not make the client call again.
func TestCallToolInputRequiredIsNotRepeated(t *testing.T) {
	f := newFakeServer(t, false, func(w http.ResponseWriter, _ *http.Request, id json.RawMessage) {
		reply(w, id, map[string]any{
			"resultType":    "input_required",
			"inputRequests": map[string]any{"q": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "which?"}}},
			"requestState":  "state-1",
		})
	})
	res, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: f.url()}, "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.Content["error"] != "input_required" {
		t.Fatalf("result = %+v, want an input_required tool error", res)
	}
	time.Sleep(500 * time.Millisecond)
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("server received %d tools/call requests, want exactly 1", n)
	}
}

func TestClientDeclaresNoCapabilities(t *testing.T) {
	var initParams atomic.Value
	f := newFakeServer(t, true, answer)
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytesReader(body))
		var req rpcRequest
		if json.Unmarshal(body, &req) == nil && req.Method == "initialize" {
			initParams.Store(string(req.Params))
		}
		inner.ServeHTTP(w, r)
	})
	if _, err := newClient().ListTools(ctx(t), broker.Target{Endpoint: f.url()}); err != nil {
		t.Fatal(err)
	}
	got, _ := initParams.Load().(string)
	var p struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(got), &p); err != nil || len(p.Capabilities) != 0 {
		t.Fatalf("initialize capabilities = %s (%v), want none", got, err)
	}
}

func bytesReader(b []byte) io.Reader { return &sliceReader{b: b} }

type sliceReader struct{ b []byte }

func (r *sliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// TestEveryRequestCarriesTheCredential: the header is on every request of a
// list and a call (discovery, initialize, the call, the session's end), and
// on none without one.
func TestEveryRequestCarriesTheCredential(t *testing.T) {
	eras(t, func(t *testing.T, legacy bool) {
		f := newFakeServer(t, legacy, answer)
		target := broker.Target{Endpoint: f.url(), Credential: broker.Credential{Header: "Authorization", Value: "Bearer v4.public.x"}}
		if _, err := newClient().ListTools(ctx(t), target); err != nil {
			t.Fatal(err)
		}
		if _, err := newClient().CallTool(ctx(t), target, "echo", nil); err != nil {
			t.Fatal(err)
		}
		auth, _ := f.headers()
		if len(auth) < 2 {
			t.Fatalf("only %d requests", len(auth))
		}
		for i, a := range auth {
			if a != "Bearer v4.public.x" {
				t.Fatalf("request %d had Authorization %q", i, a)
			}
		}

		g := newFakeServer(t, legacy, answer)
		key := broker.Target{Endpoint: g.url(), Credential: broker.Credential{Header: "X-Api-Key", Value: "k1"}}
		if _, err := newClient().CallTool(ctx(t), key, "echo", nil); err != nil {
			t.Fatal(err)
		}
		auth, apiKey := g.headers()
		for i := range apiKey {
			if apiKey[i] != "k1" || auth[i] != "" {
				t.Fatalf("request %d had X-Api-Key %q and Authorization %q", i, apiKey[i], auth[i])
			}
		}

		none := newFakeServer(t, legacy, answer)
		if _, err := newClient().CallTool(ctx(t), broker.Target{Endpoint: none.url()}, "echo", nil); err != nil {
			t.Fatal(err)
		}
		auth, apiKey = none.headers()
		for i := range auth {
			if auth[i] != "" || apiKey[i] != "" {
				t.Fatalf("request %d without a credential had %q %q", i, auth[i], apiKey[i])
			}
		}
	})
}
