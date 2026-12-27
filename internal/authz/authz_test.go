package authz_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
)

func effective(t *testing.T, spec string) *v1alpha1.EffectivePolicy {
	t.Helper()
	eff := &v1alpha1.EffectivePolicy{}
	if err := protojson.Unmarshal([]byte(`{"policies":[{"name":"p","source":"colony","spec":`+spec+`}]}`), eff); err != nil {
		t.Fatal(err)
	}
	return eff
}

var (
	subject = authz.RunSubject("acme", "r1", "bot", "bot-v1", 2, identity.Person{Issuer: "https://id.example.com", Subject: "ada"})
	pay     = policy.Tool{Name: "bank", ServerTool: "pay", RiskClass: "external-money"}
	read    = policy.Tool{Name: "bank", ServerTool: "balance", RiskClass: "read"}
)

// TestLocalDecidesAsThePolicyFunctionsDo is the default path: the seam
// gives exactly what CheckTool, NeedsApproval and CheckModel give.
func TestLocalDecidesAsThePolicyFunctionsDo(t *testing.T) {
	specs := []string{
		`{}`,
		`{"tools":{"deny":[{"riskClass":"external-money"}]}}`,
		`{"tools":{"allow":[{"tool":"bank","serverTools":["balance"]}]}}`,
		`{"approvals":[{"riskClass":"external-money","timeout":"60s"}]}`,
		`{"models":{"deny":[{"provider":"openai","name":"big"}]}}`,
		`{"models":{"allow":[{"provider":"openai"}]}}`,
	}
	for _, spec := range specs {
		eff := effective(t, spec)
		for _, tool := range []policy.Tool{pay, read} {
			list := authz.Local{}.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolList, "acme", tool, eff))
			if want := policy.CheckTool(eff, tool); !sameDenial(list.Denial, want) || list.Gate != nil {
				t.Errorf("%s %s list: %+v, want %+v", spec, tool, list, want)
			}
			call := authz.Local{}.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolCall, "acme", tool, eff))
			want := policy.CheckTool(eff, tool)
			var gate *policy.Gate
			if want == nil {
				gate = policy.NeedsApproval(eff, tool)
			}
			if !sameDenial(call.Denial, want) || !sameGate(call.Gate, gate) {
				t.Errorf("%s %s call: %+v, want %+v %+v", spec, tool, call, want, gate)
			}
		}
		for _, m := range [][2]string{{"openai", "big"}, {"openai", "small"}, {"local", "x"}} {
			got := authz.Local{}.Evaluate(context.Background(), authz.ModelRequest(subject, m[0], m[1], eff))
			if want := policy.CheckModel(eff, m[0], m[1]); !sameDenial(got.Denial, want) {
				t.Errorf("%s %v: %+v, want %+v", spec, m, got, want)
			}
		}
	}
	if d := (authz.Local{}).Evaluate(context.Background(), authz.Request{Action: authz.Action{Name: "run.delete"}}); d.Allowed() {
		t.Fatal("an unknown action was allowed")
	}
}

func sameDenial(a, b *policy.Denial) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func sameGate(a, b *policy.Gate) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// fakePDP is an AuthZEN PDP. answer decides each evaluation.
type fakePDP struct {
	srv    *httptest.Server
	answer func(req map[string]any) map[string]any
	delay  time.Duration
	status int
	raw    string

	mu     sync.Mutex
	paths  []string
	bodies []map[string]any
	auth   []string
}

func newPDP(t *testing.T, answer func(map[string]any) map[string]any) *fakePDP {
	t.Helper()
	f := &fakePDP{answer: answer}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, body)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		delay, status, raw := f.delay, f.status, f.raw
		f.mu.Unlock()
		time.Sleep(delay)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if raw != "" {
			_, _ = io.WriteString(w, raw)
			return
		}
		if evs, ok := body["evaluations"].([]any); ok {
			out := []any{}
			for _, e := range evs {
				out = append(out, f.answer(e.(map[string]any)))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"evaluations": out})
			return
		}
		_ = json.NewEncoder(w).Encode(f.answer(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePDP) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func narrowed(t *testing.T, f *fakePDP, cfg authz.PDPConfig) *authz.Narrowed {
	t.Helper()
	cfg.URL = f.srv.URL
	if cfg.Name == "" {
		cfg.Name = "central"
	}
	n, err := authz.NewNarrowed(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func deny(reason string) func(map[string]any) map[string]any {
	return func(map[string]any) map[string]any {
		return map[string]any{"decision": false, "context": map[string]any{"reason": reason}}
	}
}

func allow(map[string]any) map[string]any { return map[string]any{"decision": true} }

func TestAPDPDeniesWhatAPolicyAllows(t *testing.T) {
	f := newPDP(t, deny("payments are frozen"))
	n := narrowed(t, f, authz.PDPConfig{})
	d := n.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolCall, "acme", pay, effective(t, `{}`)))
	if d.Allowed() || d.Denial.Policy != "pdp:central" || d.Denial.Reason != "payments are frozen" {
		t.Fatalf("decision = %+v", d.Denial)
	}
	if got := f.calls(); len(got) != 1 || got[0] != "POST /access/v1/evaluation" {
		t.Fatalf("PDP calls = %v", got)
	}
	body := f.bodies[0]
	sub, _ := body["subject"].(map[string]any)
	res, _ := body["resource"].(map[string]any)
	act, _ := body["action"].(map[string]any)
	props, _ := sub["properties"].(map[string]any)
	obo, _ := props["on_behalf_of"].(map[string]any)
	if sub["type"] != "run" || sub["id"] != "acme/r1" || props["agent"] != "bot" || obo["sub"] != "ada" ||
		act["name"] != "tool.call" || res["type"] != "tool" || res["id"] != "acme/bank/pay" {
		t.Fatalf("request = %v", body)
	}
}

func TestAPDPCannotAllowWhatAPolicyDenies(t *testing.T) {
	f := newPDP(t, allow)
	n := narrowed(t, f, authz.PDPConfig{})
	eff := effective(t, `{"tools":{"deny":[{"riskClass":"external-money"}]}}`)
	d := n.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolCall, "acme", pay, eff))
	if d.Allowed() || d.Denial.Policy != "p" {
		t.Fatalf("decision = %+v, want the Policy's denial", d)
	}
	if got := f.calls(); len(got) != 0 {
		t.Fatalf("the PDP was asked about something a Policy denies: %v", got)
	}
}

func TestAPDPAllowsAndKeepsThePolicysGate(t *testing.T) {
	n := narrowed(t, newPDP(t, allow), authz.PDPConfig{})
	eff := effective(t, `{"approvals":[{"riskClass":"external-money","timeout":"60s"}]}`)
	d := n.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolCall, "acme", pay, eff))
	if !d.Allowed() || d.Gate == nil || d.Gate.Policy != "p" || d.Gate.Timeout != time.Minute {
		t.Fatalf("decision = %+v", d)
	}
}

func TestAPDPCanHoldACallForApproval(t *testing.T) {
	hold := func(map[string]any) map[string]any {
		return map[string]any{"decision": true, "context": map[string]any{"approval_required": true}}
	}
	n := narrowed(t, newPDP(t, hold), authz.PDPConfig{})
	call := n.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolCall, "acme", pay, effective(t, `{}`)))
	if !call.Allowed() || call.Gate == nil || call.Gate.Policy != "pdp:central" || call.Gate.Timeout != policy.DefaultApprovalTimeout {
		t.Fatalf("call = %+v", call)
	}
	list := n.Evaluate(context.Background(), authz.ToolRequest(subject, authz.ActionToolList, "acme", pay, effective(t, `{}`)))
	if !list.Allowed() || list.Gate != nil {
		t.Fatalf("listing = %+v; a listing is not held", list)
	}
}

func TestAPDPThatDoesNotAnswerDenies(t *testing.T) {
	req := func(t *testing.T) authz.Request {
		return authz.ToolRequest(subject, authz.ActionToolCall, "acme", read, effective(t, `{}`))
	}
	for name, setup := range map[string]func(*fakePDP){
		"down":                func(f *fakePDP) { f.srv.Close() },
		"too slow":            func(f *fakePDP) { f.delay = 500 * time.Millisecond },
		"an error":            func(f *fakePDP) { f.status = http.StatusInternalServerError },
		"a redirect":          func(f *fakePDP) { f.status = http.StatusFound },
		"not JSON":            func(f *fakePDP) { f.raw = "<html>" },
		"no decision":         func(f *fakePDP) { f.raw = `{"context":{}}` },
		"a string decision":   func(f *fakePDP) { f.raw = `{"decision":"true"}` },
		"a null answer":       func(f *fakePDP) { f.raw = `null` },
		"an unauthorized 401": func(f *fakePDP) { f.status = http.StatusUnauthorized },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPDP(t, allow)
			setup(f)
			n := narrowed(t, f, authz.PDPConfig{Timeout: 100 * time.Millisecond})
			d := n.Evaluate(context.Background(), req(t))
			if d.Allowed() || d.Denial.Policy != "pdp:central" {
				t.Fatalf("decision = %+v, want a denial by the PDP", d)
			}
		})
	}
}

func TestABatchAsksOnceAndFailsClosedOnAShortAnswer(t *testing.T) {
	var asked atomic.Int32
	f := newPDP(t, func(e map[string]any) map[string]any {
		asked.Add(1)
		res := e["resource"].(map[string]any)
		return map[string]any{"decision": res["id"] != "acme/bank/pay", "context": map[string]any{"reason_admin": map[string]string{"en": "no payments"}}}
	})
	n := narrowed(t, f, authz.PDPConfig{})
	eff := effective(t, `{"tools":{"deny":[{"tool":"files"}]}}`)
	reqs := []authz.Request{
		authz.ToolRequest(subject, authz.ActionToolList, "acme", pay, eff),
		authz.ToolRequest(subject, authz.ActionToolList, "acme", read, eff),
		authz.ToolRequest(subject, authz.ActionToolList, "acme", policy.Tool{Name: "files", ServerTool: "rm"}, eff),
	}
	got := n.EvaluateAll(context.Background(), reqs)
	if got[0].Allowed() || got[0].Denial.Reason != "no payments" || !got[1].Allowed() || got[2].Denial.Policy != "p" {
		t.Fatalf("decisions = %+v %+v %+v", got[0], got[1], got[2])
	}
	if c := f.calls(); len(c) != 1 || c[0] != "POST /access/v1/evaluations" || asked.Load() != 2 {
		t.Fatalf("calls %v, %d evaluated; want one batch of the two the Policy allows", c, asked.Load())
	}

	f.raw = `{"evaluations":[{"decision":true}]}`
	for i, d := range n.EvaluateAll(context.Background(), reqs[:2]) {
		if d.Allowed() {
			t.Fatalf("decision %d allowed from a short batch answer", i)
		}
	}
}

func TestDecisionsAreCachedForTheirTTL(t *testing.T) {
	now := time.Unix(1700000000, 0)
	f := newPDP(t, allow)
	n := narrowed(t, f, authz.PDPConfig{CacheTTL: 30 * time.Second, Now: func() time.Time { return now }})
	req := authz.ToolRequest(subject, authz.ActionToolCall, "acme", read, effective(t, `{}`))
	for range 3 {
		if !n.Evaluate(context.Background(), req).Allowed() {
			t.Fatal("denied")
		}
	}
	if c := f.calls(); len(c) != 1 {
		t.Fatalf("asked %d times within the TTL", len(c))
	}
	now = now.Add(31 * time.Second)
	n.Evaluate(context.Background(), req)
	if c := f.calls(); len(c) != 2 {
		t.Fatalf("asked %d times; the cached decision outlived its TTL", len(c))
	}

	// Without a TTL, nothing is cached.
	g := newPDP(t, allow)
	m := narrowed(t, g, authz.PDPConfig{})
	m.Evaluate(context.Background(), req)
	m.Evaluate(context.Background(), req)
	if c := g.calls(); len(c) != 2 {
		t.Fatalf("asked %d times with no cache", len(c))
	}
}

func TestThePDPTokenIsSent(t *testing.T) {
	f := newPDP(t, allow)
	n := narrowed(t, f, authz.PDPConfig{Token: "s3cret"})
	n.Evaluate(context.Background(), authz.ModelRequest(subject, "openai", "small", effective(t, `{}`)))
	if f.auth[0] != "Bearer s3cret" {
		t.Fatalf("Authorization = %q", f.auth[0])
	}
	if strings.Contains(f.bodies[0]["resource"].(map[string]any)["id"].(string), "s3cret") {
		t.Fatal("the token is in the request")
	}
}

func TestNewNarrowedChecksItsConfig(t *testing.T) {
	for name, cfg := range map[string]authz.PDPConfig{
		"no URL":                  {},
		"not a URL":               {URL: "pdp"},
		"a query":                 {URL: "https://pdp.example.org/?x=1"},
		"credentials":             {URL: "https://u:p@pdp.example.org"},
		"a token over plain http": {URL: "http://pdp.example.org", Token: "t"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := authz.NewNarrowed(cfg, nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	n, err := authz.NewNarrowed(authz.PDPConfig{URL: "https://pdp.example.org/"}, nil)
	if err != nil || n.By() != "pdp:pdp.example.org" {
		t.Fatalf("default name: %v, %v", n, err)
	}
}
