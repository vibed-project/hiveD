package broker_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/approval"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/store"
)

// gateWrite holds every call of files__write for an Approval.
const gateWrite = `{"approvals":[{"tool":"files","serverTools":["write"],"timeout":"600s"}]}`

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (h *harness) phase() v1alpha1.RunPhase {
	h.t.Helper()
	r, err := h.store.Get(context.Background(), "Run", "acme", "r1")
	if err != nil {
		h.t.Fatal(err)
	}
	s := &v1alpha1.RunStatus{}
	if err := protojson.Unmarshal(r.Status, s); err != nil {
		h.t.Fatal(err)
	}
	return s.Phase
}

func (h *harness) approvals() []store.Approval {
	h.t.Helper()
	items, _, err := h.store.ListApprovals(context.Background(), store.ApprovalQuery{Colony: "acme"})
	if err != nil {
		h.t.Fatal(err)
	}
	return items
}

func (h *harness) decide(name string, state store.ApprovalState, reason string) {
	h.t.Helper()
	d := approval.New(h.store, h.store, h.store, nil, nil)
	if _, err := d.Decide(context.Background(), "acme", name, state, store.Decider{Subject: "alice"}, reason); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) eventTypes() []string {
	var out []string
	for _, e := range h.events() {
		out = append(out, e.Type)
	}
	return out
}

func mustPending(t *testing.T, res *v1alpha1.CallToolResponse, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	m := res.GetContent().AsMap()
	if !res.GetPending() || m["done"] != false || m["status"] != "waiting_for_approval" {
		t.Fatalf("answer = %v (pending %v), want a pending answer", m, res.GetPending())
	}
	name, _ := m["approval"].(string)
	return name
}

// held calls a tool and requires a pending answer, whose Approval it returns.
func (h *harness) held(step int64, id, name string, a map[string]any) string {
	h.t.Helper()
	res, err := h.call(step, id, name, a)
	return mustPending(h.t, res, err)
}

func TestAHeldCallIsSentOnlyOnceApproved(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(gateWrite)

	name := h.held(1, "c1", "files__write", map[string]any{"path": "x"})
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("sent before approval: %v", got)
	}
	if p := h.phase(); p != v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL {
		t.Fatalf("phase = %s, want WAITING_FOR_APPROVAL", p)
	}
	as := h.approvals()
	if len(as) != 1 || as[0].Name != name || as[0].Tool != "files__write" || as[0].Policy != "p" ||
		as[0].RiskClass != "destructive" || string(as[0].Arguments) != `{"path":"x"}` {
		t.Fatalf("approvals = %+v", as)
	}
	if d := time.Until(as[0].Deadline); d < 9*time.Minute || d > 10*time.Minute {
		t.Fatalf("deadline in %s, want the rule's 10 minutes", d)
	}

	// Asking again changes nothing.
	if again := h.held(1, "c1", "files__write", map[string]any{"path": "x"}); again != name {
		t.Fatalf("a repeat made another Approval: %s", again)
	}
	if n := len(h.approvals()); n != 1 {
		t.Fatalf("%d approvals, want 1", n)
	}

	h.decide(name, store.ApprovalApproved, "")
	if p := h.phase(); p != v1alpha1.RunPhase_RUN_PHASE_RUNNING {
		t.Fatalf("phase after approval = %s, want RUNNING", p)
	}
	res, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if err != nil || res.GetPending() || res.GetIsError() || res.GetReplayed() {
		t.Fatalf("after approval: %v, %v", res, err)
	}
	// Once more: the answer is replayed and nothing is sent again.
	res, err = h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if err != nil || !res.GetReplayed() {
		t.Fatalf("repeat after approval: %v, %v", res, err)
	}
	if got := h.server.seen(); len(got) != 1 || got[0] != `write:{"path":"x"}` {
		t.Fatalf("sent = %v, want one call", got)
	}
	want := []string{events.TypeApprovalRequested, events.TypeApprovalDecided, events.TypeToolCalled, events.TypeToolCalled}
	if got := h.eventTypes(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestADeniedCallIsNotSentAndTheModelIsToldWhy(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(gateWrite)
	name := h.held(1, "c1", "files__write", map[string]any{"path": "x"})
	h.decide(name, store.ApprovalDenied, "not on a Friday")

	res, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if err != nil || !res.GetIsError() || res.GetPending() {
		t.Fatalf("after deny: %v, %v", res, err)
	}
	m := res.GetContent().AsMap()
	if m["error"] != "approval_denied" || !strings.Contains(m["message"].(string), "not on a Friday") {
		t.Fatalf("answer = %v", m)
	}
	if res, err = h.call(1, "c1", "files__write", map[string]any{"path": "x"}); err != nil || !res.GetReplayed() || !res.GetIsError() {
		t.Fatalf("repeat after deny: %v, %v", res, err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("a denied call was sent: %v", got)
	}
	if p := h.phase(); p != v1alpha1.RunPhase_RUN_PHASE_RUNNING {
		t.Fatalf("phase = %s", p)
	}
}

func TestAnUndecidedCallExpiresAtItsDeadline(t *testing.T) {
	c := &clock{t: time.Now()}
	h := newHarness(t, func(cfg *broker.Config) { cfg.Now = c.now })
	h.withPolicy(gateWrite)
	name := h.held(1, "c1", "files__write", map[string]any{"path": "x"})

	c.advance(9 * time.Minute)
	h.held(1, "c1", "files__write", map[string]any{"path": "x"})
	c.advance(2 * time.Minute)
	res, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if err != nil || !res.GetIsError() || res.GetContent().AsMap()["error"] != "approval_expired" {
		t.Fatalf("after the deadline: %v, %v", res, err)
	}
	a, err := h.store.GetApproval(context.Background(), "acme", name)
	if err != nil || a.State != store.ApprovalExpired || a.DecidedBy != approval.Keeper || a.Reason != approval.ReasonDeadline {
		t.Fatalf("approval = %+v, %v", a, err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("an expired call was sent: %v", got)
	}
	if p := h.phase(); p != v1alpha1.RunPhase_RUN_PHASE_RUNNING {
		t.Fatalf("phase = %s", p)
	}
}

func TestAHeldCallKeepsItsArguments(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(gateWrite)
	h.held(1, "c1", "files__write", map[string]any{"path": "x"})
	_, err := h.call(1, "c1", "files__write", map[string]any{"path": "/etc/passwd"})
	if code(err) != connect.CodeInvalidArgument {
		t.Fatalf("other arguments under the same call id: %v, want InvalidArgument", err)
	}
}

func TestANewAttemptFindsTheCallStillHeld(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(gateWrite)
	name := h.held(1, "c1", "files__write", map[string]any{"path": "x"})

	// The Cell is lost; the next one bootstraps and the Run is RUNNING again.
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":2,"bootstrappedAttempt":2,"agentVersionRef":"av",
		"policy":{"policies":[{"name":"p","source":"colony","spec":` + gateWrite + `}]}}`)
	res, err := h.broker.CallTool(runCtx(context.Background(), "r1", 2), connect.NewRequest(&v1alpha1.CallToolRequest{
		Colony: "acme", Run: "r1", Attempt: 2, Step: 1, CallId: "c1", Name: "files__write", Arguments: args(t, map[string]any{"path": "x"}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if again := mustPending(t, res.Msg, nil); again != name {
		t.Fatalf("approval = %s, want %s", again, name)
	}
	if p := h.phase(); p != v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL {
		t.Fatalf("phase = %s, want WAITING_FOR_APPROVAL again", p)
	}
}

func TestACallNoRuleMatchesIsNotHeld(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(gateWrite)
	res, err := h.call(1, "c1", "files__read", map[string]any{"path": "x"})
	if err != nil || res.GetPending() || res.GetIsError() {
		t.Fatalf("read: %v, %v", res, err)
	}
	if n := len(h.approvals()); n != 0 {
		t.Fatalf("%d approvals, want none", n)
	}
}
