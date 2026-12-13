//go:build acceptance

package acceptance

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

// M2's definition of done for Policies (ADR-0009), in the Colony "guarded"
// of testdata/policy.yaml.
const guarded = "guarded"

func waitingForApproval(s *v1alpha1.RunStatus) bool {
	return s.GetPhase() == v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL && s.GetCellRef() != ""
}

// pending returns the Run's one pending Approval, once there is one.
func (e *env) pending(t *testing.T, run string) *v1alpha1.Approval {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		res, err := e.approvals.List(context.Background(), connect.NewRequest(&v1alpha1.ListApprovalsRequest{
			Colony: guarded, Run: run, State: v1alpha1.ApprovalState_APPROVAL_STATE_PENDING,
		}))
		if err == nil && len(res.Msg.GetItems()) == 1 {
			return res.Msg.GetItems()[0]
		}
		if err == nil && len(res.Msg.GetItems()) > 1 {
			t.Fatalf("%s: %d pending Approvals, want 1", run, len(res.Msg.GetItems()))
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: no pending Approval (%v)", run, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// decide runs hived approve, asking again while the Keeper is away.
func (e *env) decide(t *testing.T, name string, extra ...string) {
	t.Helper()
	args := append([]string{"--server", e.server, "--token", e.token, "--colony", guarded, "approve", name}, extra...)
	var out []byte
	var err error
	for range 60 {
		if out, err = exec.Command(e.cli, args...).CombinedOutput(); err == nil { //nolint:gosec // the test's own CLI
			t.Logf("hived approve: %s", strings.TrimSpace(string(out)))
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("hived approve %s: %v\n%s", name, err, out)
}

// sleeps counts the sleep calls that were sent and answered, not replayed.
func sleeps(evs []event) int {
	n := 0
	for _, ev := range evs {
		p := ev.Payload
		if ev.Type == "ToolCalled" && p["tool"] == "hello-tools__sleep" && p["outcome"] == "completed" && p["replayed"] == false {
			n++
		}
	}
	return n
}

func payloadsOf(evs []event, kind string) []map[string]any {
	var out []map[string]any
	for _, ev := range evs {
		if ev.Type == kind {
			out = append(out, ev.Payload)
		}
	}
	return out
}

// checkApprovalEvents checks that the call was held once and decided once,
// as decision, by whom it should be.
func checkApprovalEvents(t *testing.T, evs []event, decision string) {
	t.Helper()
	req, dec := payloadsOf(evs, "ApprovalRequested"), payloadsOf(evs, "ApprovalDecided")
	if len(req) != 1 || req[0]["tool"] != "hello-tools__sleep" || req[0]["policy"] != "gated" {
		t.Fatalf("ApprovalRequested %v, want one for sleep by gated", req)
	}
	if len(dec) != 1 || dec[0]["decision"] != decision || dec[0]["approval"] != req[0]["approval"] {
		t.Fatalf("ApprovalDecided %v, want one %s", dec, decision)
	}
	if by, _ := dec[0]["decided_by"].(string); by == "" || by == "hived-keeper" {
		t.Fatalf("decided by %q, want the operator", by)
	}
}

// A Policy denies a tool and a model. The Run is never offered the tool and
// a call to it is refused unsent; a Run of the denied model fails before it
// gets a Cell. Each refusal is a PolicyDenied Event.
func TestAPolicyDeniesAToolAndAModel(t *testing.T) {
	e := setup(t)

	t.Run("tool", func(t *testing.T) {
		run := name("nosy")
		e.start(t, guarded, "nosy", run)
		s := e.finish(t, guarded, run)
		expectSucceeded(t, s, "greet:tool_denied")
		evs := e.eventsOf(t, guarded, run)
		denied := payloadsOf(evs, "PolicyDenied")
		// Once when scheduled, for the declared tool taken away, and once
		// for the call.
		if len(denied) != 2 {
			t.Fatalf("PolicyDenied %v, want two", denied)
		}
		for _, p := range denied {
			if p["what"] != "tool" || p["subject"] != "hello-tools__greet" || p["policy"] != "guard" {
				t.Fatalf("PolicyDenied %v", p)
			}
		}
		for _, ev := range payloadsOf(evs, "ToolCalled") {
			if ev["outcome"] != "denied" {
				t.Fatalf("a call of greet was sent: %v", ev)
			}
		}
	})

	t.Run("model", func(t *testing.T) {
		run := name("forbidden")
		e.start(t, guarded, "forbidden", run)
		s := e.finish(t, guarded, run)
		if s.GetPhase() != v1alpha1.RunPhase_RUN_PHASE_FAILED || !strings.Contains(s.GetMessage(), `Policy "guard"`) {
			t.Fatalf("phase %s (%q), want FAILED by the Policy guard", s.GetPhase(), s.GetMessage())
		}
		evs := e.eventsOf(t, guarded, run)
		denied := payloadsOf(evs, "PolicyDenied")
		if len(denied) != 1 || denied[0]["what"] != "model" || denied[0]["subject"] != "fake/forbidden" {
			t.Fatalf("PolicyDenied %v, want one for the model", denied)
		}
		if count(evs, "CellProvisioned") != 0 {
			t.Fatal("a Run of a denied model got a Cell")
		}
	})
}

// A call the Policy gated holds waits for a person: the Run shows
// WAITING_FOR_APPROVAL, nothing is sent, and hived approve lets it through,
// once.
func TestAnApprovedCallIsSentOnce(t *testing.T) {
	e := setup(t)
	run := name("careful")
	e.start(t, guarded, "careful", run)
	e.await(t, guarded, run, 2*time.Minute, "WAITING_FOR_APPROVAL", waitingForApproval)
	a := e.pending(t, run)
	if a.GetTool() != "hello-tools__sleep" || a.GetArguments().AsMap()["seconds"] != float64(1) {
		t.Fatalf("approval %v", a)
	}
	if n := sleeps(e.eventsOf(t, guarded, run)); n != 0 {
		t.Fatalf("%d sleeps sent before the approval", n)
	}
	e.decide(t, a.GetName())

	s := e.finish(t, guarded, run)
	expectSucceeded(t, s, "result:")
	evs := e.eventsOf(t, guarded, run)
	if n := sleeps(evs); n != 1 {
		t.Fatalf("%d sleeps sent, want 1", n)
	}
	checkApprovalEvents(t, evs, "approved")
}

// hived approve --deny sends nothing and tells the model why.
func TestADeniedCallIsNotSent(t *testing.T) {
	e := setup(t)
	run := name("careful")
	e.start(t, guarded, "careful", run)
	e.await(t, guarded, run, 2*time.Minute, "WAITING_FOR_APPROVAL", waitingForApproval)
	e.decide(t, e.pending(t, run).GetName(), "--deny", "--reason", "not now")

	s := e.finish(t, guarded, run)
	expectSucceeded(t, s, "result:approval_denied")
	evs := e.eventsOf(t, guarded, run)
	if n := sleeps(evs); n != 0 {
		t.Fatalf("%d sleeps sent, want none", n)
	}
	checkApprovalEvents(t, evs, "denied")
	if dec := payloadsOf(evs, "ApprovalDecided"); dec[0]["reason"] != "not now" {
		t.Fatalf("reason %v", dec[0]["reason"])
	}
}

// Killing the Cell while a call waits loses nothing: the next Cell asks
// about the same call, the Approval is still the one pending, and the call is
// sent once when it is approved.
func TestKillTheCellWhileACallWaits(t *testing.T) {
	e := setup(t)
	run := name("careful")
	e.start(t, guarded, "careful", run)
	s := e.await(t, guarded, run, 2*time.Minute, "WAITING_FOR_APPROVAL", waitingForApproval)
	first := e.pending(t, run).GetName()
	e.engineCmd(t, "kill", s.GetCellRef())
	t.Logf("%s: killed the Cell of attempt %d while it waited", run, s.GetAttempt())

	e.await(t, guarded, run, 3*time.Minute, "the next Cell waiting", func(s *v1alpha1.RunStatus) bool {
		return s.GetAttempt() == 2 && waitingForApproval(s)
	})
	if again := e.pending(t, run).GetName(); again != first {
		t.Fatalf("the next Cell's call made Approval %s, want %s", again, first)
	}
	e.decide(t, first)

	s = e.finish(t, guarded, run)
	expectSucceeded(t, s, "result:")
	evs := e.eventsOf(t, guarded, run)
	if n := sleeps(evs); n != 1 {
		t.Fatalf("%d sleeps sent, want 1", n)
	}
	checkApprovalEvents(t, evs, "approved")
}

// Restarting the Keeper while a call waits loses nothing either.
func TestKeeperRestartWhileACallWaits(t *testing.T) {
	e := setup(t)
	run := name("careful")
	e.start(t, guarded, "careful", run)
	e.await(t, guarded, run, 2*time.Minute, "WAITING_FOR_APPROVAL", waitingForApproval)
	ap := e.pending(t, run).GetName()
	e.engineCmd(t, "restart", e.keeper)
	t.Logf("%s: restarted the Keeper while a call waited", run)
	e.decide(t, ap)

	s := e.finish(t, guarded, run)
	expectSucceeded(t, s, "result:")
	evs := e.eventsOf(t, guarded, run)
	if n := sleeps(evs); n != 1 {
		t.Fatalf("%d sleeps sent, want 1", n)
	}
	checkApprovalEvents(t, evs, "approved")
}
