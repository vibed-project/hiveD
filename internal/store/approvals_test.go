package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

type approvalBacking interface {
	ToolCallStore
	ApprovalStore
}

func sampleApproval(colony, name string) Approval {
	return Approval{
		Colony: colony, Name: name, Run: "r1", Attempt: 1, Tool: "files__write", RiskClass: "write",
		Policy: "careful", Arguments: []byte(`{"path":"x"}`), Deadline: time.Now().Add(time.Hour),
	}
}

// runApprovalStoreConformance is the ApprovalStore contract both stores
// satisfy. Run UIDs and Colonies are unique per subtest, so a shared database
// needs no reset.
func runApprovalStoreConformance(t *testing.T, s approvalBacking) {
	t.Helper()
	ctx := context.Background()

	request := func(t *testing.T, colony, run string, step int64, id string) (ToolCall, Approval) {
		t.Helper()
		c := sampleCall(run, step, id)
		c.Colony = colony
		a := sampleApproval(colony, NewApprovalName(time.Now()))
		rec, created, err := s.RequestApproval(ctx, c, a)
		if err != nil || !created {
			t.Fatalf("request approval: created=%v, %v", created, err)
		}
		return rec, a
	}

	t.Run("a request records a pending call and its Approval, once", func(t *testing.T) {
		colony, run := "c-"+newUID()[:8], newUID()
		rec, a := request(t, colony, run, 2, "call_1")
		if rec.State != ToolCallPending {
			t.Fatalf("call state = %q, want pending", rec.State)
		}
		got, err := s.GetApproval(ctx, colony, a.Name)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != ApprovalPending || got.RunUID != run || got.Step != 2 || got.CallID != "call_1" ||
			string(got.Arguments) != `{"path":"x"}` || got.RequestedAt.IsZero() || got.Policy != "careful" {
			t.Fatalf("approval = %+v", got)
		}
		byCall, err := s.ApprovalForCall(ctx, run, 2, "call_1")
		if err != nil || byCall.Name != a.Name {
			t.Fatalf("approval for call = %+v, %v", byCall, err)
		}
		// A repeat changes nothing and makes no second Approval.
		c := sampleCall(run, 2, "call_1")
		c.Colony = colony
		again, created, err := s.RequestApproval(ctx, c, sampleApproval(colony, NewApprovalName(time.Now())))
		if err != nil || created || again.State != ToolCallPending {
			t.Fatalf("repeat: %+v, created=%v, %v", again, created, err)
		}
		if n, err := s.OpenApprovals(ctx, run); err != nil || n != 1 {
			t.Fatalf("open approvals = %d, %v; want 1", n, err)
		}
	})

	t.Run("a call already begun is returned, and no Approval is made", func(t *testing.T) {
		colony, run := "c-"+newUID()[:8], newUID()
		c := sampleCall(run, 1, "call_1")
		c.Colony = colony
		if _, _, err := s.BeginToolCall(ctx, c); err != nil {
			t.Fatal(err)
		}
		rec, created, err := s.RequestApproval(ctx, c, sampleApproval(colony, NewApprovalName(time.Now())))
		if err != nil || created || rec.State != ToolCallStarted {
			t.Fatalf("request: %+v, created=%v, %v", rec, created, err)
		}
		if _, err := s.ApprovalForCall(ctx, run, 1, "call_1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("approval for call: %v, want ErrNotFound", err)
		}
	})

	t.Run("an Approval is decided once", func(t *testing.T) {
		colony, run := "c-"+newUID()[:8], newUID()
		_, a := request(t, colony, run, 1, "call_1")
		at := time.Now().Truncate(time.Millisecond)
		got, err := s.DecideApproval(ctx, colony, a.Name, ApprovalApproved, Decider{Subject: "alice"}, "looks fine", at)
		if err != nil || got.State != ApprovalApproved || got.DecidedBy != "alice" || got.Reason != "looks fine" || !got.DecidedAt.Equal(at) {
			t.Fatalf("decide: %+v, %v", got, err)
		}
		cur, err := s.DecideApproval(ctx, colony, a.Name, ApprovalDenied, Decider{Subject: "bob"}, "", at)
		if !errors.Is(err, ErrConflict) || cur.State != ApprovalApproved || cur.DecidedBy != "alice" {
			t.Fatalf("second decision: %+v, %v; want ErrConflict and the first decision", cur, err)
		}
		if got, _ := s.GetApproval(ctx, colony, a.Name); got.DecidedByIss != "" {
			t.Fatalf("an operator token's decision has issuer %q", got.DecidedByIss)
		}
		_, b := request(t, colony, run, 1, "call_2")
		ada := Decider{Subject: "ada", Issuer: "https://id.example.com"}
		if got, err := s.DecideApproval(ctx, colony, b.Name, ApprovalDenied, ada, "", at); err != nil || got.DecidedBy != "ada" || got.DecidedByIss != ada.Issuer {
			t.Fatalf("a person's decision: %+v, %v", got, err)
		}
		if got, err := s.GetApproval(ctx, colony, b.Name); err != nil || got.DecidedByIss != ada.Issuer {
			t.Fatalf("a person's decision read back: %+v, %v", got, err)
		}
		if _, err := s.DecideApproval(ctx, colony, "ap-missing", ApprovalDenied, Decider{Subject: "bob"}, "", at); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		if _, err := s.DecideApproval(ctx, colony, a.Name, ApprovalPending, Decider{Subject: "bob"}, "", at); !errors.Is(err, ErrInvalidApproval) {
			t.Fatalf("decide pending: %v", err)
		}
		if n, _ := s.OpenApprovals(ctx, run); n != 0 {
			t.Fatalf("open approvals = %d, want 0", n)
		}
	})

	t.Run("an approved call starts once", func(t *testing.T) {
		colony, run := "c-"+newUID()[:8], newUID()
		request(t, colony, run, 1, "call_1")
		if err := s.StartApprovedCall(ctx, run, 1, "call_1"); err != nil {
			t.Fatal(err)
		}
		if err := s.StartApprovedCall(ctx, run, 1, "call_1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second start: %v, want ErrNotFound", err)
		}
		if c, _ := s.GetToolCall(ctx, run, 1, "call_1"); c.State != ToolCallStarted {
			t.Fatalf("state = %q", c.State)
		}
	})

	t.Run("a denied call is finished from pending", func(t *testing.T) {
		colony, run := "c-"+newUID()[:8], newUID()
		request(t, colony, run, 1, "call_1")
		if err := s.FinishToolCall(ctx, run, 1, "call_1", ToolCallUnknown, nil, true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("finish pending as unknown: %v, want ErrNotFound", err)
		}
		if err := s.FinishToolCall(ctx, run, 1, "call_1", ToolCallCompleted, []byte(`{"error":"approval_denied"}`), true); err != nil {
			t.Fatal(err)
		}
		if c, _ := s.GetToolCall(ctx, run, 1, "call_1"); c.State != ToolCallCompleted || !c.IsError {
			t.Fatalf("call = %+v", c)
		}
	})

	t.Run("lists filter by Run and state, oldest first, in pages", func(t *testing.T) {
		colony := "c-" + newUID()[:8]
		runA, runB := newUID(), newUID()
		var names []string
		for i, run := range []string{runA, runB, runA} {
			c := sampleCall(run, int64(i), "call")
			c.Colony = colony
			c.Run = map[string]string{runA: "ra", runB: "rb"}[run]
			a := sampleApproval(colony, NewApprovalName(time.Now().Add(time.Duration(i)*time.Millisecond)))
			if _, _, err := s.RequestApproval(ctx, c, a); err != nil {
				t.Fatal(err)
			}
			names = append(names, a.Name)
		}
		if _, err := s.DecideApproval(ctx, colony, names[2], ApprovalDenied, Decider{Subject: "alice"}, "", time.Now()); err != nil {
			t.Fatal(err)
		}
		list := func(q ApprovalQuery) []string {
			t.Helper()
			q.Colony = colony
			items, _, err := s.ListApprovals(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, a := range items {
				out = append(out, a.Name)
			}
			return out
		}
		if got := list(ApprovalQuery{}); len(got) != 3 || got[0] != names[0] || got[2] != names[2] {
			t.Fatalf("all = %v, want %v", got, names)
		}
		if got := list(ApprovalQuery{Run: "ra"}); len(got) != 2 {
			t.Fatalf("run ra = %v", got)
		}
		if got := list(ApprovalQuery{State: ApprovalPending}); len(got) != 2 || got[1] != names[1] {
			t.Fatalf("pending = %v", got)
		}
		page, next, err := s.ListApprovals(ctx, ApprovalQuery{Colony: colony, PageSize: 2})
		if err != nil || len(page) != 2 || next == "" {
			t.Fatalf("page 1: %d items, next %q, %v", len(page), next, err)
		}
		rest, next, err := s.ListApprovals(ctx, ApprovalQuery{Colony: colony, PageSize: 2, PageToken: next})
		if err != nil || len(rest) != 1 || rest[0].Name != names[2] || next != "" {
			t.Fatalf("page 2: %+v, next %q, %v", rest, next, err)
		}
		if other, _, _ := s.ListApprovals(ctx, ApprovalQuery{Colony: "c-other-" + newUID()[:8]}); len(other) != 0 {
			t.Fatalf("another colony sees %d", len(other))
		}
		pending, err := s.PendingApprovals(ctx, runA)
		if err != nil || len(pending) != 1 || pending[0].Name != names[0] {
			t.Fatalf("pending of run A = %+v, %v", pending, err)
		}
	})

	t.Run("an Approval goes with its call when that is purged, but a pending call stays", func(t *testing.T) {
		colony, run := "c-"+newUID()[:8], newUID()
		_, decided := request(t, colony, run, 1, "call_1")
		_, waiting := request(t, colony, run, 2, "call_2")
		if _, err := s.DecideApproval(ctx, colony, decided.Name, ApprovalDenied, Decider{Subject: "alice"}, "", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishToolCall(ctx, run, 1, "call_1", ToolCallCompleted, []byte(`{}`), true); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PurgeToolCalls(ctx, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetApproval(ctx, colony, decided.Name); !errors.Is(err, ErrNotFound) {
			t.Fatalf("decided approval after purge: %v, want ErrNotFound", err)
		}
		if _, err := s.GetApproval(ctx, colony, waiting.Name); err != nil {
			t.Fatalf("pending approval after purge: %v", err)
		}
	})
}

func TestMemoryStore_ApprovalStoreConformance(t *testing.T) {
	runApprovalStoreConformance(t, NewMemoryStore())
}

func TestApprovalNamesSortByTime(t *testing.T) {
	t0 := time.Now()
	a, b := NewApprovalName(t0), NewApprovalName(t0.Add(time.Millisecond))
	if a >= b || len(a) != len(b) {
		t.Fatalf("%q and %q do not sort by time", a, b)
	}
}
