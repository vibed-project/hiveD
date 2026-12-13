package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/approval"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

type approvalFixture struct {
	t     *testing.T
	store *store.MemoryStore
	h     *ApprovalHandler
	run   store.Resource
}

func newApprovalFixture(t *testing.T) *approvalFixture {
	t.Helper()
	ms := store.NewMemoryStore()
	f := &approvalFixture{t: t, store: ms, h: NewApprovalHandler(ms, ms, ms)}
	f.run = f.setRun(`{"phase":"RUN_PHASE_WAITING_FOR_APPROVAL","attempt":1,"bootstrappedAttempt":1}`)
	return f
}

func (f *approvalFixture) setRun(status string) store.Resource {
	f.t.Helper()
	ctx := context.Background()
	r, err := f.store.Get(ctx, "Run", "acme", "r1")
	if err != nil {
		r, err = f.store.Apply(ctx, store.Resource{Kind: "Run", Colony: "acme", Name: "r1", Spec: []byte(`{"agentRef":"bot"}`), Status: []byte(status)}, nil)
	} else {
		r.Status = []byte(status)
		r, err = f.store.ApplyStatus(ctx, r, r.ResourceVersion)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *approvalFixture) phase() v1alpha1.RunPhase {
	f.t.Helper()
	r, err := f.store.Get(context.Background(), "Run", "acme", "r1")
	if err != nil {
		f.t.Fatal(err)
	}
	s := &v1alpha1.RunStatus{}
	if err := protojson.Unmarshal(r.Status, s); err != nil {
		f.t.Fatal(err)
	}
	return s.Phase
}

// hold records a held call and returns its Approval's name.
func (f *approvalFixture) hold(step int64, deadline time.Time) string {
	f.t.Helper()
	c := store.ToolCall{RunUID: f.run.UID, Step: step, CallID: "c1", Colony: "acme", Run: "r1", Attempt: 1,
		Tool: "bank__pay", Fingerprint: "fp"}
	a := store.Approval{Colony: "acme", Name: store.NewApprovalName(time.Now()), RiskClass: "external-money",
		Policy: "money", Arguments: []byte(`{"amount":12}`), Deadline: deadline}
	if _, created, err := f.store.RequestApproval(context.Background(), c, a); err != nil || !created {
		f.t.Fatalf("hold: %v", err)
	}
	return a.Name
}

func operator(colony string) context.Context {
	return identity.WithPrincipal(context.Background(), identity.Principal{Kind: identity.KindOperator, Subject: "alice", Colony: colony})
}

func (f *approvalFixture) decide(ctx context.Context, name string, decision v1alpha1.ApprovalState, reason string) (*v1alpha1.Approval, error) {
	res, err := f.h.Decide(ctx, connect.NewRequest(&v1alpha1.DecideApprovalRequest{Colony: "acme", Name: name, Decision: decision, Reason: reason}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func TestApproveDecidesAndResumesTheRun(t *testing.T) {
	f := newApprovalFixture(t)
	name := f.hold(1, time.Now().Add(time.Hour))

	a, err := f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "ok")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED || a.DecidedBy != "alice" || a.Reason != "ok" ||
		a.DecidedAt == nil || a.Arguments.AsMap()["amount"] != float64(12) || a.Tool != "bank__pay" {
		t.Fatalf("approval = %v", a)
	}
	if p := f.phase(); p != v1alpha1.RunPhase_RUN_PHASE_RUNNING {
		t.Fatalf("phase = %s, want RUNNING", p)
	}
	es, _ := f.store.ListEvents(context.Background(), "acme", "r1", 0, 10)
	if len(es) != 1 || es[0].Type != events.TypeApprovalDecided || !strings.Contains(string(es[0].Payload), `"decided_by":"alice"`) {
		t.Fatalf("events = %+v", es)
	}

	// The same decision again is answered with it; another is refused.
	if _, err := f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "ok"); err != nil {
		t.Fatalf("same decision again: %v", err)
	}
	_, err = f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_DENIED, "")
	requireCode(t, err, connect.CodeFailedPrecondition)
}

func TestARunStaysWaitingWhileAnotherCallIsHeld(t *testing.T) {
	f := newApprovalFixture(t)
	first := f.hold(1, time.Now().Add(time.Hour))
	f.hold(2, time.Now().Add(time.Hour))
	if _, err := f.decide(operator("acme"), first, v1alpha1.ApprovalState_APPROVAL_STATE_DENIED, "no"); err != nil {
		t.Fatal(err)
	}
	if p := f.phase(); p != v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL {
		t.Fatalf("phase = %s, want WAITING_FOR_APPROVAL", p)
	}
}

func TestDecideRefusesWhatCannotBeDecided(t *testing.T) {
	t.Run("bad requests", func(t *testing.T) {
		f := newApprovalFixture(t)
		name := f.hold(1, time.Now().Add(time.Hour))
		_, err := f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_PENDING, "")
		requireCode(t, err, connect.CodeInvalidArgument)
		_, err = f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_EXPIRED, "")
		requireCode(t, err, connect.CodeInvalidArgument)
		_, err = f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_DENIED, strings.Repeat("x", maxApprovalReasonLen+1))
		requireCode(t, err, connect.CodeInvalidArgument)
		_, err = f.decide(operator("acme"), "ap-missing", v1alpha1.ApprovalState_APPROVAL_STATE_DENIED, "")
		requireCode(t, err, connect.CodeNotFound)
	})
	t.Run("past its deadline", func(t *testing.T) {
		f := newApprovalFixture(t)
		name := f.hold(1, time.Now().Add(-time.Second))
		_, err := f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "")
		requireCode(t, err, connect.CodeFailedPrecondition)
		a, _ := f.store.GetApproval(context.Background(), "acme", name)
		if a.State != store.ApprovalExpired || a.Reason != approval.ReasonDeadline {
			t.Fatalf("approval = %+v", a)
		}
	})
	t.Run("its Run has ended", func(t *testing.T) {
		f := newApprovalFixture(t)
		name := f.hold(1, time.Now().Add(time.Hour))
		f.setRun(`{"phase":"RUN_PHASE_CANCELLED","attempt":1}`)
		_, err := f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "")
		requireCode(t, err, connect.CodeFailedPrecondition)
		a, _ := f.store.GetApproval(context.Background(), "acme", name)
		if a.State != store.ApprovalExpired || a.Reason != approval.ReasonRunEnded {
			t.Fatalf("approval = %+v", a)
		}
	})
}

func TestApprovalsStayInTheirColony(t *testing.T) {
	f := newApprovalFixture(t)
	name := f.hold(1, time.Now().Add(time.Hour))
	other := operator("globex")

	_, err := f.decide(other, name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "")
	requireCode(t, err, connect.CodePermissionDenied)
	_, err = f.h.Get(other, connect.NewRequest(&v1alpha1.GetApprovalRequest{Colony: "acme", Name: name}))
	requireCode(t, err, connect.CodePermissionDenied)
	// In its own Colony, that operator does not find it.
	_, err = f.h.Get(other, connect.NewRequest(&v1alpha1.GetApprovalRequest{Name: name}))
	requireCode(t, err, connect.CodeNotFound)
	res, err := f.h.List(other, connect.NewRequest(&v1alpha1.ListApprovalsRequest{}))
	if err != nil || len(res.Msg.Items) != 0 {
		t.Fatalf("list in globex: %v, %v", res, err)
	}
	a, _ := f.store.GetApproval(context.Background(), "acme", name)
	if a.State != store.ApprovalPending {
		t.Fatalf("state = %s", a.State)
	}
}

func TestListApprovals(t *testing.T) {
	f := newApprovalFixture(t)
	first := f.hold(1, time.Now().Add(time.Hour))
	f.hold(2, time.Now().Add(time.Hour))
	if _, err := f.decide(operator("acme"), first, v1alpha1.ApprovalState_APPROVAL_STATE_DENIED, ""); err != nil {
		t.Fatal(err)
	}
	list := func(req *v1alpha1.ListApprovalsRequest) int {
		t.Helper()
		res, err := f.h.List(operator("acme"), connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Msg.Items)
	}
	if n := list(&v1alpha1.ListApprovalsRequest{}); n != 2 {
		t.Fatalf("all = %d", n)
	}
	if n := list(&v1alpha1.ListApprovalsRequest{State: v1alpha1.ApprovalState_APPROVAL_STATE_PENDING}); n != 1 {
		t.Fatalf("pending = %d", n)
	}
	if n := list(&v1alpha1.ListApprovalsRequest{Run: "r2"}); n != 0 {
		t.Fatalf("run r2 = %d", n)
	}
	_, err := f.h.List(operator("acme"), connect.NewRequest(&v1alpha1.ListApprovalsRequest{Run: "Not A Name"}))
	requireCode(t, err, connect.CodeInvalidArgument)
}
