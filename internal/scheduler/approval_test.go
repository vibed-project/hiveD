package scheduler_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/approval"
	"github.com/vibed-project/hiveD/internal/store"
)

const waiting = v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL

// hold records a call of the Run held for an Approval, as the Tool Broker
// does, and returns the Approval's name.
func (h *harness) hold(run string, deadline time.Time) string {
	h.t.Helper()
	r := h.run(run)
	c := store.ToolCall{RunUID: r.Resource.UID, Step: 1, CallID: "c1", Colony: "acme", Run: run, Attempt: r.Status.Attempt,
		Tool: "bank__pay", Fingerprint: "fp"}
	a := store.Approval{Colony: "acme", Name: store.NewApprovalName(h.clock.Now()), RiskClass: "external-money",
		Policy: "money", Arguments: []byte(`{}`), Deadline: deadline}
	if _, _, err := h.store.RequestApproval(context.Background(), c, a); err != nil {
		h.t.Fatal(err)
	}
	if _, err := approval.New(h.store, h.store, h.store, h.clock.Now, quiet()).Sync(context.Background(), "acme", run, r.Resource.UID); err != nil {
		h.t.Fatal(err)
	}
	return a.Name
}

func (h *harness) approvalState(name string) store.Approval {
	h.t.Helper()
	a, err := h.store.GetApproval(context.Background(), "acme", name)
	if err != nil {
		h.t.Fatal(err)
	}
	return a
}

// A waiting Run keeps its Cell and its heartbeats; when nobody decides by
// the deadline, the Scheduler expires the Approval and the Run goes on.
func TestAnApprovalNobodyDecidesExpires(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	name := h.hold("r1", h.clock.Now().Add(10*time.Minute))
	h.expect("r1", waiting, 1)

	h.clock.advance(5 * time.Minute)
	d.mustHeartbeat(1, "")
	h.tick()
	h.expect("r1", waiting, 1)

	h.clock.advance(6 * time.Minute)
	d.mustHeartbeat(1, "")
	h.tick()
	h.expect("r1", running, 1)
	if a := h.approvalState(name); a.State != store.ApprovalExpired || a.Reason != approval.ReasonDeadline {
		t.Fatalf("approval = %+v", a)
	}
	h.expectEvents("r1", "RunScheduled", "CellProvisioned", "ApprovalDecided")
}

// A waiting Run is still watched: a silent Cell is lost, and the Approval
// stays for the next one.
func TestAWaitingRunWhoseCellGoesSilentIsLost(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	name := h.hold("r1", h.clock.Now().Add(time.Hour))
	h.clock.advance(2 * time.Minute)
	h.tick()
	h.expect("r1", scheduling, 2)
	if a := h.approvalState(name); a.State != store.ApprovalPending {
		t.Fatalf("approval = %+v, want it still pending", a)
	}
}

// When a waiting Run ends, here by cancel, its open Approvals expire.
func TestOpenApprovalsExpireWhenTheRunEnds(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	name := h.hold("r1", h.clock.Now().Add(time.Hour))
	h.cancelRun("r1")
	d.mustHeartbeat(1, "")
	h.tick()
	if err := h.exec.Exit(d.cell, 0); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.expect("r1", cancelled, 1)
	if a := h.approvalState(name); a.State != store.ApprovalExpired || a.Reason != approval.ReasonRunEnded {
		t.Fatalf("approval = %+v", a)
	}
}

// The time limit counts the time spent waiting (ADR-0009).
func TestTheTimeLimitCountsTheWait(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version(func(v *v1alpha1.AgentVersionSpec) {
		v.Limits = &v1alpha1.LimitsSpec{Timeout: durationpb.New(30 * time.Minute)}
	}))
	h.newRun("r1")
	h.tick()
	d := h.droneIn("r1", 1)
	d.mustBootstrap()
	name := h.hold("r1", h.clock.Now().Add(time.Hour))
	h.clock.advance(31 * time.Minute)
	d.mustHeartbeat(1, "")
	h.tick()
	h.expect("r1", v1alpha1.RunPhase_RUN_PHASE_TIMED_OUT, 1)
	if a := h.approvalState(name); a.State != store.ApprovalExpired {
		t.Fatalf("approval = %+v", a)
	}
}

// A Run left waiting with nothing open, because the phase change of a
// decision was lost, is moved back to RUNNING by the Scheduler.
func TestAWaitingRunWithNothingOpenResumes(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	name := h.hold("r1", h.clock.Now().Add(time.Hour))
	if _, err := h.store.DecideApproval(context.Background(), "acme", name, store.ApprovalApproved, store.Decider{Subject: "alice"}, "", h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	h.expect("r1", waiting, 1)
	h.tick()
	h.expect("r1", running, 1)
}
