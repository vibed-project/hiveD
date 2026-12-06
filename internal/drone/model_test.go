package drone_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/drone"
	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/scheduler"
	"github.com/vibed-project/hiveD/internal/store"
)

func TestTheEnvironmentNamesMatchTheScheduler(t *testing.T) {
	for got, want := range map[string]string{
		drone.EnvKeeperURL: scheduler.EnvKeeperURL, drone.EnvBootstrapToken: scheduler.EnvBootstrapToken,
		drone.EnvColony: scheduler.EnvColony, drone.EnvRun: scheduler.EnvRun, drone.EnvAttempt: scheduler.EnvAttempt,
	} {
		if got != want {
			t.Errorf("the Drone reads %q, the Scheduler sets %q", got, want)
		}
	}
}

func TestGatewayModelParsesReplies(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		header map[string]string
		check  func(t *testing.T, r drone.Reply, err error)
	}{
		"text": {200, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`, nil, func(t *testing.T, r drone.Reply, err error) {
			if err != nil || r.Content != "hi" || len(r.ToolCalls) != 0 {
				t.Fatalf("%+v %v", r, err)
			}
		}},
		"parts": {200, `{"choices":[{"message":{"content":[{"type":"text","text":"a"},{"type":"image","x":1},{"type":"text","text":"b"}]}}]}`, nil, func(t *testing.T, r drone.Reply, err error) {
			if err != nil || r.Content != "ab" {
				t.Fatalf("%+v %v", r, err)
			}
		}},
		"tool calls": {200, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"x","type":"function","function":{"name":"echo","arguments":"{}"}}]}}]}`, nil, func(t *testing.T, r drone.Reply, err error) {
			if err != nil || len(r.ToolCalls) != 1 || r.ToolCalls[0].ID != "x" || r.ToolCalls[0].Function.Name != "echo" {
				t.Fatalf("%+v %v", r, err)
			}
		}},
		"no choices": {200, `{"choices":[]}`, nil, func(t *testing.T, _ drone.Reply, err error) {
			if err == nil {
				t.Fatal("no error")
			}
		}},
		"refusal": {403, `{"error":{"message":"out","type":"permission_error","code":"run_token_budget_exhausted"}}`, nil, func(t *testing.T, _ drone.Reply, err error) {
			var me *drone.ModelError
			if !errors.As(err, &me) || me.Status != 403 || me.Code != "run_token_budget_exhausted" {
				t.Fatalf("%v", err)
			}
		}},
		"rate limit": {429, `{"error":{"code":"rate_limited"}}`, map[string]string{"Retry-After": "3"}, func(t *testing.T, _ drone.Reply, err error) {
			var me *drone.ModelError
			if !errors.As(err, &me) || me.RetryAfter != 3*time.Second {
				t.Fatalf("%v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer tok" {
					t.Errorf("request to %s with %q", r.URL.Path, r.Header.Get("Authorization"))
				}
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			m := &drone.GatewayModel{URL: srv.URL + "/v1/", Model: "small", Bearer: func() string { return "tok" }}
			r, err := m.Complete(context.Background(), []drone.Message{{Role: "user", Content: "x"}}, nil)
			tc.check(t, r, err)
		})
	}
}

func TestGatewayModelReportsAnUnreachableGateway(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	m := &drone.GatewayModel{URL: url, Model: "small", Bearer: func() string { return "tok" }}
	_, err := m.Complete(context.Background(), []drone.Message{{Role: "user", Content: "x"}}, nil)
	var me *drone.ModelError
	if err == nil || errors.As(err, &me) {
		t.Fatalf("err = %v, want a transport failure and not a gateway refusal", err)
	}
}

// What the Drone sends must pass the real Model Gateway's checks, and the
// gateway's reply must be what the Drone reads. This runs the whole loop
// against the real gateway with its fake provider.
func TestTheDroneTalksToTheRealModelGateway(t *testing.T) {
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier("test", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemoryStore()
	apply := func(kind, name, spec, status string) {
		t.Helper()
		res := store.Resource{Kind: kind, Colony: "acme", Name: name, Spec: []byte(spec)}
		if status != "" {
			res.Status = []byte(status)
		}
		if _, err := st.Apply(context.Background(), res, nil); err != nil {
			t.Fatal(err)
		}
	}
	apply("AgentVersion", "av", `{"agent":"bot","model":{"provider":"p","name":"small"}}`, "")
	apply("Run", "r1", `{"agentRef":"bot"}`, `{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av"}`)
	fake := &gateway.Fake{Script: []gateway.Turn{
		{Content: "Looking.", ToolCalls: []gateway.FakeToolCall{{Name: "echo", Arguments: `{"n":1}`}}},
		{Content: "Done with it."},
	}}
	g, err := gateway.New(gateway.Config{Providers: map[string]gateway.Provider{"p": fake}}, verifier, st, st,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	defer srv.Close()
	token, err := identity.NewIssuer("test", key).Run(identity.RunGrant{Colony: "acme", Run: "r1", Attempt: 1, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	r := newRig()
	r.keeper.identity = token
	r.keeper.manifest.AgentVersion.Spec.Model = &v1alpha1.ModelSpec{Provider: "p", Name: "small"}
	r.keeper.manifest.ModelGatewayUrl = srv.URL + gateway.BasePath
	out, err, _ := r.run(t, 1, func(c *drone.Config) {
		c.Model = func(m *v1alpha1.RunManifest) drone.Model {
			return &drone.GatewayModel{URL: m.GetModelGatewayUrl(), Model: m.GetAgentVersion().GetSpec().GetModel().GetName(), Bearer: c.Tokens.Bearer}
		}
	})
	fin := r.keeper.finished()
	if err != nil || out != drone.Finished || len(fin) != 1 || fin[0].Phase != v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED {
		t.Fatalf("outcome %v, err %v, finish %v", out, err, fin)
	}
	if got := fin[0].Result.AsMap()["output"]; got != "Done with it." {
		t.Fatalf("output = %v", got)
	}
	cp, _ := r.mem.Load(context.Background())
	b, _ := json.Marshal(cp.Messages)
	if !strings.Contains(string(b), "echoed") {
		t.Fatalf("the tool's result did not reach the transcript: %s", b)
	}
}
