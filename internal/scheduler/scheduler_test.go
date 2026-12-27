package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/scheduler"
	"github.com/vibed-project/hiveD/internal/store"
)

const (
	scheduling = v1alpha1.RunPhase_RUN_PHASE_SCHEDULING
	running    = v1alpha1.RunPhase_RUN_PHASE_RUNNING
	succeeded  = v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED
	failed     = v1alpha1.RunPhase_RUN_PHASE_FAILED
	cancelled  = v1alpha1.RunPhase_RUN_PHASE_CANCELLED
	timedOut   = v1alpha1.RunPhase_RUN_PHASE_TIMED_OUT
)

// started returns a harness with one Run whose Cell exists.
func started(t *testing.T) (*harness, *drone) {
	t.Helper()
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.tick()
	h.expect("r1", scheduling, 1)
	return h, h.droneIn("r1", 1)
}

func TestRunFromPendingToSucceeded(t *testing.T) {
	h, d := started(t)
	cell := h.oneCell(1)
	s := h.expect("r1", scheduling, 1)
	if s.CellRef != cell.Ref || s.Executor != "fake" || s.AgentVersionRef != "bot-v1" {
		t.Fatalf("status = %v", s)
	}
	for name, want := range map[string]string{
		scheduler.EnvKeeperURL: keeperURL, scheduler.EnvColony: "acme", scheduler.EnvRun: "r1",
		scheduler.EnvAttempt: "1", "GREETING": "hi",
	} {
		if d.env[name] != want {
			t.Fatalf("env %s = %q, want %q", name, d.env[name], want)
		}
	}

	wantCode(t, d.emit("RunStarted"), connect.CodePermissionDenied) // a bootstrap token only bootstraps
	_, err := d.heartbeat(1, "")
	wantCode(t, err, connect.CodePermissionDenied)

	boot := d.mustBootstrap()
	if boot.Resume || boot.Manifest.AgentVersion.Spec.Instructions != "count" ||
		boot.Manifest.Run.Spec.AgentRef != "bot" || boot.IdentityToken == "" {
		t.Fatalf("bootstrap = %v", boot)
	}
	s = h.expect("r1", running, 1)
	if s.StartedAt == nil || s.BootstrappedAttempt != 1 {
		t.Fatalf("status = %v", s)
	}
	if err := d.emit("RunStarted"); err != nil {
		t.Fatalf("RunStarted: %v", err)
	}
	wantCode(t, d.emit("RunFinished"), connect.CodeFailedPrecondition)

	if resp := d.mustHeartbeat(2, "kv/a@2"); len(resp.Signals) != 0 || resp.IdentityToken != "" {
		t.Fatalf("heartbeat = %v", resp)
	}
	d.mustHeartbeat(1, "") // a late report moves nothing backwards
	s = h.expect("r1", running, 1)
	if s.Steps != 2 || s.Checkpoint != "kv/a@2" || s.Tokens.Total != 4 {
		t.Fatalf("progress = %v", s)
	}

	h.tick()
	h.expect("r1", running, 1)
	if err := d.finish(succeeded, "42"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	s = h.expect("r1", succeeded, 1)
	if s.Result.Fields["answer"].GetStringValue() != "42" || s.FinishedAt == nil || s.Steps != 3 {
		t.Fatalf("status = %v", s)
	}
	if err := d.emit("RunFinished"); err != nil {
		t.Fatalf("RunFinished: %v", err)
	}
	wantCode(t, d.emit("ModelCalled"), connect.CodeFailedPrecondition)

	// A lost reply can be retried; a different outcome cannot replace it.
	if err := d.finish(succeeded, "42"); err != nil {
		t.Fatalf("repeated finish: %v", err)
	}
	wantCode(t, d.finish(succeeded, "43"), connect.CodeFailedPrecondition)
	wantCode(t, d.finish(failed, "42"), connect.CodeFailedPrecondition)
	_, err = d.heartbeat(4, "")
	wantCode(t, err, connect.CodeFailedPrecondition)

	// The Cell gets time to exit before it is removed.
	h.tick()
	h.oneCell(1)
	h.clock.advance(11 * time.Second)
	h.tick()
	if len(h.cells()) != 0 {
		t.Fatalf("cells left: %+v", h.cells())
	}
	h.expect("r1", succeeded, 1)
	h.expectEvents("r1", "RunScheduled", "CellProvisioned", "RunStarted", "RunFinished")
}

func TestFinishedCellThatExitsIsRemovedAtOnce(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	if err := d.finish(failed, "no"); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.Exit(d.cell, 0); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.expect("r1", failed, 1)
	if len(h.cells()) != 0 {
		t.Fatalf("cells left: %+v", h.cells())
	}
}

func TestBootstrapSucceedsOnce(t *testing.T) {
	h, d := started(t)
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			same := *d
			_, err := same.bootstrap()
			results <- err
		})
	}
	wg.Wait()
	close(results)
	won := 0
	for err := range results {
		if err == nil {
			won++
			continue
		}
		wantCode(t, err, connect.CodeFailedPrecondition)
	}
	if won != 1 {
		t.Fatalf("%d bootstraps succeeded, want 1", won)
	}
	_, err := d.bootstrap()
	wantCode(t, err, connect.CodeFailedPrecondition)
	h.expect("r1", running, 1)
}

func TestReplacedCellIsLockedOut(t *testing.T) {
	for _, bootstrapped := range []bool{true, false} {
		t.Run(fmt.Sprint("bootstrapped=", bootstrapped), func(t *testing.T) {
			h, old := started(t)
			bootstrapToken := old.token
			if bootstrapped {
				old.mustBootstrap()
				old.mustHeartbeat(5, "kv/a@5")
			}
			if err := h.exec.Exit(old.cell, 1); err != nil {
				t.Fatal(err)
			}
			h.tick() // notices the loss and keeps the stopped Cell for its logs
			s := h.expect("r1", scheduling, 2)
			if s.CellRef != "" || !strings.Contains(s.Message, "exited with code 1") {
				t.Fatalf("status = %v", s)
			}
			if c := h.cells(); len(c) != 1 || c[0].Handle != old.cell || c[0].Status.State != executor.StateExited {
				t.Fatalf("cells = %+v, want only the stopped old one", c)
			}

			check := func() {
				t.Helper()
				if bootstrapped {
					_, err := old.heartbeat(9, "stale")
					wantCode(t, err, connect.CodeFailedPrecondition)
					wantCode(t, old.finish(succeeded, "stale"), connect.CodeFailedPrecondition)
					wantCode(t, old.emit("ModelCalled"), connect.CodeFailedPrecondition)
					wantCode(t, old.emit("RunFinished"), connect.CodeFailedPrecondition)
				}
				again := *old
				again.token = bootstrapToken
				_, err := again.bootstrap()
				wantCode(t, err, connect.CodeFailedPrecondition)
			}
			check() // before the new Cell exists

			h.tick()
			next := h.droneIn("r1", 2)
			h.oneCell(2)
			boot := next.mustBootstrap()
			wantCheckpoint := ""
			if bootstrapped {
				wantCheckpoint = "kv/a@5"
			}
			if !boot.Resume || boot.CheckpointRef != wantCheckpoint {
				t.Fatalf("resume = %v checkpoint = %q", boot.Resume, boot.CheckpointRef)
			}
			check() // and while it runs
			if s := h.expect("r1", running, 2); s.Checkpoint != wantCheckpoint {
				t.Fatalf("a stale report changed the status: %v", s)
			}
			h.expectEvents("r1", "RunScheduled", "CellProvisioned", "CellLost", "CellProvisioned")
		})
	}
}

func TestLossReasonsAndAttemptLimit(t *testing.T) {
	h, d := started(t)

	// 1: a running Drone goes silent.
	d.mustBootstrap()
	h.clock.advance(59 * time.Second)
	h.tick()
	h.expect("r1", running, 1)
	h.clock.advance(2 * time.Second)
	h.tick()
	h.expect("r1", scheduling, 2)
	// The silent Cell was still running. The sweep stopped it and kept it.
	if c := h.cells(); len(c) != 1 || c[0].Status.State != executor.StateExited {
		t.Fatalf("cells = %+v, want the stopped first one", c)
	}

	// 2: the new Drone never bootstraps.
	h.tick()
	h.oneCell(2)
	h.clock.advance(2*time.Minute + time.Second)
	h.tick()
	s := h.expect("r1", scheduling, 3)
	if !strings.Contains(s.Message, "did not bootstrap") {
		t.Fatalf("message = %q", s.Message)
	}

	// 3: the Cell disappears. No attempts are left.
	h.tick()
	if err := h.exec.Executor.Destroy(context.Background(), h.oneCell(3)); err != nil {
		t.Fatal(err)
	}
	h.tick()
	s = h.expect("r1", failed, 3)
	if !strings.Contains(s.Message, "gave up after 3 attempts") || s.FinishedAt == nil {
		t.Fatalf("status = %v", s)
	}
	for range 3 {
		h.tick()
	}
	if len(h.cells()) != 0 || h.exec.provisions != 3 {
		t.Fatalf("cells %+v after %d provisions", h.cells(), h.exec.provisions)
	}
	h.expectEvents("r1", "RunScheduled", "CellProvisioned", "CellLost", "CellProvisioned", "CellLost", "CellProvisioned", "CellLost")
}

func TestCancel(t *testing.T) {
	t.Run("pending", func(t *testing.T) {
		h := newHarness(t)
		h.apply("AgentVersion", "acme", "bot-v1", version())
		h.newRun("r1")
		h.cancelRun("r1")
		h.tick()
		h.expect("r1", cancelled, 0)
		if h.exec.provisions != 0 {
			t.Fatal("a cancelled Run got a Cell")
		}
		h.expectEvents("r1", "RunCancelled")
	})

	t.Run("before bootstrap", func(t *testing.T) {
		h, d := started(t)
		h.cancelRun("r1")
		_, err := d.bootstrap() // refused even before the Scheduler notices
		wantCode(t, err, connect.CodeFailedPrecondition)
		h.tick()
		h.expect("r1", cancelled, 1)
		if len(h.cells()) != 0 {
			t.Fatalf("cells left: %+v", h.cells())
		}
	})

	t.Run("drone obeys", func(t *testing.T) {
		h, d := started(t)
		d.mustBootstrap()
		h.cancelRun("r1")
		if got := d.mustHeartbeat(1, "").Signals; len(got) != 1 || got[0] != v1alpha1.ControlSignal_CONTROL_SIGNAL_CANCEL {
			t.Fatalf("signals = %v", got)
		}
		h.tick()
		h.expect("r1", running, 1)
		h.oneCell(1)
		if err := h.exec.Exit(d.cell, 0); err != nil {
			t.Fatal(err)
		}
		h.tick()
		h.expect("r1", cancelled, 1)
		h.expectEvents("r1", "RunScheduled", "CellProvisioned", "RunCancelled")
	})

	t.Run("drone exits before the scheduler sees the cancel", func(t *testing.T) {
		h, d := started(t)
		d.mustBootstrap()
		h.cancelRun("r1")
		if err := h.exec.Exit(d.cell, 0); err != nil {
			t.Fatal(err)
		}
		h.tick()
		h.tick()
		h.expect("r1", cancelled, 1)
		if h.exec.provisions != 1 {
			t.Fatalf("provisions = %d", h.exec.provisions)
		}
	})

	t.Run("drone ignores it", func(t *testing.T) {
		h, d := started(t)
		d.mustBootstrap()
		h.cancelRun("r1")
		h.tick()
		for range 3 {
			h.clock.advance(9 * time.Second)
			d.mustHeartbeat(1, "")
			h.tick()
			h.expect("r1", running, 1)
		}
		h.clock.advance(4 * time.Second)
		h.tick()
		h.expect("r1", cancelled, 1)
		if len(h.cells()) != 0 {
			t.Fatalf("cells left: %+v", h.cells())
		}
	})

	t.Run("a result that arrives first stands", func(t *testing.T) {
		h, d := started(t)
		d.mustBootstrap()
		h.cancelRun("r1")
		h.tick()
		if err := d.finish(succeeded, "42"); err != nil {
			t.Fatal(err)
		}
		h.tick()
		h.expect("r1", succeeded, 1)
	})
}

func TestTimeLimitCoversEveryAttempt(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version(func(v *v1alpha1.AgentVersionSpec) {
		v.Limits = &v1alpha1.LimitsSpec{Timeout: durationpb.New(100 * time.Second)}
	}))
	h.newRun("r1")
	h.tick()
	d := h.droneIn("r1", 1)
	h.clock.advance(90 * time.Second) // waiting to start does not count
	d.mustBootstrap()
	h.clock.advance(50 * time.Second)
	if err := h.exec.Exit(d.cell, 1); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.tick()
	h.droneIn("r1", 2).mustBootstrap()
	h.restart() // a restart does not extend the limit
	h.clock.advance(49 * time.Second)
	h.tick()
	h.expect("r1", running, 2)
	h.clock.advance(2 * time.Second)
	h.tick()
	h.expect("r1", timedOut, 2)
	if len(h.cells()) != 0 {
		t.Fatalf("cells left: %+v", h.cells())
	}
	h.expectEvents("r1", "RunScheduled", "CellProvisioned", "CellLost", "CellProvisioned", "RunTimedOut")
}

func TestRestartMidProvisionLeavesOneCell(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	// The Cell is created, but the Keeper dies before recording it.
	h.store.refuseWrite = func(r store.Resource) error {
		if strings.Contains(string(r.Status), "cellRef") {
			return errBoom
		}
		return nil
	}
	h.tick()
	if s := h.expect("r1", scheduling, 1); s.CellRef != "" {
		t.Fatalf("status = %v", s)
	}
	first := h.oneCell(1)
	h.store.refuseWrite = nil

	h.restart()
	h.tick()
	if s := h.expect("r1", scheduling, 1); s.CellRef != first.Ref {
		t.Fatalf("cell_ref = %q, want %q", s.CellRef, first.Ref)
	}
	if got := h.oneCell(1); got != first {
		t.Fatalf("cell = %v, want %v", got, first)
	}
	// The surviving Cell's original token still works.
	h.droneIn("r1", 1).mustBootstrap()
}

func TestNextCellWaitsForTheOldOneToStop(t *testing.T) {
	t.Run("the engine cannot stop it", func(t *testing.T) {
		h, d := started(t)
		d.mustBootstrap()
		h.exec.set(&h.exec.signalErr, errBoom)
		h.exec.set(&h.exec.statusErr, errBoom)
		h.clock.advance(61 * time.Second)
		h.tick() // silent, and the engine cannot say: lost, but not stoppable
		h.expect("r1", scheduling, 2)
		for range 3 {
			h.tick()
			h.restart()
		}
		h.oneCell(1)
		if h.exec.provisions != 1 {
			t.Fatalf("provisioned a second Cell while the first may be alive (%d provisions)", h.exec.provisions)
		}

		h.exec.set(&h.exec.signalErr, nil)
		h.exec.set(&h.exec.statusErr, nil)
		h.tick() // stops it; Signal does not wait, so the next pass checks
		h.tick()
		h.oneCell(2)
		if got := h.keptAttempts(); !slices.Equal(got, []int32{1, 2}) {
			t.Fatalf("kept attempts %v, want the stopped first Cell kept", got)
		}
	})

	t.Run("the stop takes a while", func(t *testing.T) {
		h, d := started(t)
		d.mustBootstrap()
		h.exec.mu.Lock()
		h.exec.signalIgnored = true
		h.exec.mu.Unlock()
		h.clock.advance(61 * time.Second)
		for range 3 {
			h.tick()
		}
		h.expect("r1", scheduling, 2)
		h.oneCell(1)
		if h.exec.provisions != 1 {
			t.Fatalf("provisioned a second Cell before the first stopped (%d provisions)", h.exec.provisions)
		}

		if err := h.exec.Exit(d.cell, 137); err != nil {
			t.Fatal(err)
		}
		h.tick()
		h.oneCell(2)
	})
}

func TestListFailureBlocksProvision(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.exec.set(&h.exec.listErr, errBoom)
	if err := h.sched.Tick(context.Background()); err == nil {
		t.Fatal("Tick hid the sweep failure")
	}
	if h.exec.provisions != 0 {
		t.Fatal("provisioned without knowing which Cells exist")
	}
}

func TestAnEngineThatCannotAnswerLosesNothing(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	h.exec.set(&h.exec.statusErr, errBoom)
	for range 5 {
		h.clock.advance(30 * time.Second)
		d.mustHeartbeat(1, "")
		h.tick()
	}
	h.expect("r1", running, 1)
}

func TestKeeperDowntimeIsNotHeldAgainstCells(t *testing.T) {
	for _, bootstrapped := range []bool{true, false} {
		t.Run(fmt.Sprint("bootstrapped=", bootstrapped), func(t *testing.T) {
			h, d := started(t)
			phase, grace := scheduling, 2*time.Minute
			if bootstrapped {
				d.mustBootstrap()
				phase, grace = running, time.Minute
			}
			h.clock.advance(time.Hour)
			h.restart()
			h.tick()
			h.expect("r1", phase, 1)
			h.clock.advance(grace - time.Second)
			h.tick()
			h.expect("r1", phase, 1)
			h.clock.advance(2 * time.Second)
			h.tick()
			h.expect("r1", scheduling, 2)
		})
	}
}

// A Drone calls Finish and exits right after the Scheduler read the Run: the
// loss the Scheduler is about to record must not replace the result.
func TestFinishBeatsALossDecidedOnOldData(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	h.exec.beforeStatus = func() {
		if err := d.finish(succeeded, "42"); err != nil {
			t.Errorf("finish: %v", err)
		}
		if err := h.exec.Exit(d.cell, 0); err != nil {
			t.Errorf("exit: %v", err)
		}
	}
	h.tick()
	h.tick()
	h.expect("r1", succeeded, 1)
	if h.exec.provisions != 1 {
		t.Fatalf("provisions = %d", h.exec.provisions)
	}
	h.expectEvents("r1", "RunScheduled", "CellProvisioned")
}

func TestConcurrentFinishAndLossHaveOneWinner(t *testing.T) {
	outcomes := map[v1alpha1.RunPhase]int{}
	for i := range 40 {
		h, d := started(t)
		d.mustBootstrap()
		h.clock.advance(61 * time.Second) // the Scheduler will call it lost
		var wg sync.WaitGroup
		var finishErr error
		wg.Go(func() {
			time.Sleep(time.Duration(i%8) * 100 * time.Microsecond)
			finishErr = d.finish(succeeded, "42")
		})
		wg.Go(func() { h.tick() })
		wg.Wait()
		s := h.run("r1").Status
		outcomes[s.Phase]++
		switch {
		case finishErr == nil && s.Phase == succeeded && s.Attempt == 1:
		case finishErr != nil && s.Phase == scheduling && s.Attempt == 2 && s.Result == nil:
			wantCode(t, finishErr, connect.CodeFailedPrecondition)
		default:
			t.Fatalf("both or neither won: phase %s attempt %d, finish err %v", s.Phase, s.Attempt, finishErr)
		}
	}
	t.Logf("outcomes: %v", outcomes)
}

func TestDroneFasterThanTheCellRecord(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	var once sync.Once
	var booted *drone
	h.store.refuseWrite = func(r store.Resource) error {
		if strings.Contains(string(r.Status), "cellRef") && !strings.Contains(string(r.Status), "startedAt") {
			var err error
			once.Do(func() {
				h.store.refuseWrite = nil
				booted = h.droneIn("r1", 1)
				_, err = booted.bootstrap()
			})
			return err
		}
		return nil
	}
	h.tick()
	s := h.expect("r1", running, 1)
	if booted == nil || s.CellRef != h.oneCell(1).Ref {
		t.Fatalf("status = %v", s)
	}
}

func TestRunningRunWithoutCellRefAdoptsItsCell(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.store.refuseWrite = func(r store.Resource) error {
		if strings.Contains(string(r.Status), "cellRef") {
			return errBoom
		}
		return nil
	}
	h.tick()
	h.droneIn("r1", 1).mustBootstrap()
	h.store.refuseWrite = nil
	h.tick()
	if s := h.expect("r1", running, 1); s.CellRef != h.oneCell(1).Ref {
		t.Fatalf("status = %v", s)
	}
	if h.exec.provisions != 1 {
		t.Fatalf("provisions = %d, want the existing Cell to be adopted", h.exec.provisions)
	}
}

func TestSweep(t *testing.T) {
	h, d := started(t)
	ctx := context.Background()
	orphan := func(run, uid string, attempt int32) {
		t.Helper()
		_, err := h.exec.Executor.Provision(ctx, executor.CellSpec{
			ID: executor.CellID{Colony: "acme", Run: run, RunUID: uid, Attempt: attempt}, Image: "x",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	orphan("gone", "uid-gone", 1)             // no such Run
	orphan("r1", "uid-of-an-earlier-r1", 1)   // another Run of that name
	orphan("r1", h.run("r1").Resource.UID, 7) // not the current attempt

	// An unreadable store must not get anything destroyed.
	h.store.getErr = errBoom
	h.tick()
	if len(h.cells()) != 4 {
		t.Fatalf("cells = %+v", h.cells())
	}
	h.store.getErr = nil
	h.tick()
	if got := h.oneCell(1); got != d.cell {
		t.Fatalf("kept %v, want %v", got, d.cell)
	}
}

func TestTransientProvisionFailureRetries(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.exec.FailNextProvision(errors.New("engine busy"))
	h.tick()
	s := h.expect("r1", scheduling, 1)
	if !strings.Contains(s.Message, "engine busy") {
		t.Fatalf("message = %q", s.Message)
	}
	h.tick() // too soon to retry
	if h.exec.provisions != 1 {
		t.Fatalf("provisions = %d", h.exec.provisions)
	}
	h.clock.advance(6 * time.Second)
	h.tick()
	if s = h.expect("r1", scheduling, 1); s.CellRef == "" || s.Message != "" {
		t.Fatalf("status = %v", s)
	}
}

type echoingExecutor struct {
	*flakyExecutor
	err error
}

func (e echoingExecutor) Provision(_ context.Context, s executor.CellSpec) (executor.CellHandle, error) {
	return executor.CellHandle{}, fmt.Errorf("%w: request was %s", e.err, s.Env[scheduler.EnvBootstrapToken])
}

func TestProvisionErrorsNeverStoreTheToken(t *testing.T) {
	for _, cause := range []error{executor.ErrUnsupported, executor.ErrInvalidSpec, errBoom} {
		t.Run(cause.Error(), func(t *testing.T) {
			h := newHarness(t)
			h.apply("AgentVersion", "acme", "bot-v1", version())
			h.newRun("r1")
			s, err := scheduler.New(context.Background(), scheduler.Config{KeeperURL: keeperURL, Now: h.clock.Now},
				h.store, h.store, echoingExecutor{h.exec, cause}, h.issuer, quiet())
			if err != nil {
				t.Fatal(err)
			}
			h.sched = s
			h.tick()
			status := h.run("r1").Status
			if strings.Contains(status.Message, "v4.public.") || !strings.Contains(status.Message, "[redacted]") {
				t.Fatalf("message = %q", status.Message)
			}
			want := failed // retrying cannot help
			if errors.Is(cause, errBoom) {
				want = scheduling
			}
			if status.Phase != want {
				t.Fatalf("phase = %s, want %s", status.Phase, want)
			}
		})
	}
}

func TestVersionResolution(t *testing.T) {
	named := func(v string) *v1alpha1.AgentVersionSpec {
		return version(func(s *v1alpha1.AgentVersionSpec) { s.Version = v })
	}
	two := map[string]*v1alpha1.AgentVersionSpec{"bot-a": named("v1"), "bot-b": named("v2")}
	other := version(func(s *v1alpha1.AgentVersionSpec) { s.Agent = "other" })
	for _, tc := range []struct {
		name     string
		versions map[string]*v1alpha1.AgentVersionSpec
		want     string // Run spec.version
		current  string // Agent status.current
		ref      string
		failure  string
	}{
		{name: "only one", versions: map[string]*v1alpha1.AgentVersionSpec{"bot-a": named("v1"), "x": other}, ref: "bot-a"},
		{name: "by version", versions: two, want: "v2", ref: "bot-b"},
		{name: "by resource name", versions: two, want: "bot-a", ref: "bot-a"},
		{name: "current", versions: two, current: "bot-b", ref: "bot-b"},
		{name: "version beats current", versions: two, current: "bot-b", want: "v1", ref: "bot-a"},
		{name: "several and no choice", versions: two, failure: "set spec.version"},
		{name: "none", failure: "has no versions"},
		{name: "unknown", versions: two, want: "v9", failure: `no version "v9"`},
		{name: "another agent's", versions: map[string]*v1alpha1.AgentVersionSpec{"x": other}, want: "x", failure: "no version"},
		{name: "ambiguous", versions: map[string]*v1alpha1.AgentVersionSpec{"a": named("v1"), "b": named("v1")}, want: "v1", failure: "ambiguous: a, b"},
		{name: "current missing", versions: two, current: "gone", failure: "does not exist"},
		{name: "no image", versions: map[string]*v1alpha1.AgentVersionSpec{"a": version(func(s *v1alpha1.AgentVersionSpec) { s.Runtime = nil })}, failure: "no Cell image"},
		{name: "reserved env", versions: map[string]*v1alpha1.AgentVersionSpec{"a": version(func(s *v1alpha1.AgentVersionSpec) {
			s.Runtime.Env = map[string]string{"hived_keeper_url": "http://evil"}
		})}, failure: "reserved"},
		{name: "bad env name", versions: map[string]*v1alpha1.AgentVersionSpec{"a": version(func(s *v1alpha1.AgentVersionSpec) {
			s.Runtime.Env = map[string]string{"A=B": "c"}
		})}, failure: "invalid cell spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			for name, spec := range tc.versions {
				h.apply("AgentVersion", "acme", name, spec)
			}
			if tc.current != "" {
				a, err := h.store.Get(context.Background(), "Agent", "acme", "bot")
				if err != nil {
					t.Fatal(err)
				}
				a.Status = []byte(fmt.Sprintf(`{"current":%q}`, tc.current))
				if _, err := h.store.ApplyStatus(context.Background(), a, a.ResourceVersion); err != nil {
					t.Fatal(err)
				}
			}
			h.newRun("r1", func(s *v1alpha1.RunSpec) { s.Version = tc.want })
			h.tick()
			s := h.run("r1").Status
			if tc.failure != "" {
				if s.Phase != failed || !strings.Contains(s.Message, tc.failure) {
					t.Fatalf("phase %s, message %q, want failure %q", s.Phase, s.Message, tc.failure)
				}
				if len(h.cells()) != 0 {
					t.Fatalf("cells = %+v", h.cells())
				}
				return
			}
			if s.Phase != scheduling || s.AgentVersionRef != tc.ref {
				t.Fatalf("phase %s, version %q (%q), want %q", s.Phase, s.AgentVersionRef, s.Message, tc.ref)
			}
		})
	}
}

func TestDefaultImage(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version(func(s *v1alpha1.AgentVersionSpec) { s.Runtime = nil }))
	h.newRun("r1")
	s, err := scheduler.New(context.Background(), scheduler.Config{KeeperURL: keeperURL, DefaultImage: "default:1", Now: h.clock.Now},
		h.store, h.store, h.exec, h.issuer, quiet())
	if err != nil {
		t.Fatal(err)
	}
	h.sched = s
	h.tick()
	spec, err := h.exec.Spec(h.oneCell(1))
	if err != nil || spec.Image != "default:1" {
		t.Fatalf("image = %q, err %v", spec.Image, err)
	}
}

func TestLaneHint(t *testing.T) {
	for _, tc := range []struct{ name, agent, run, want string }{
		{"none", "", "", ""},
		{"agent version", "general", "", "general"},
		{"run", "", "fast", "fast"},
		{"run over agent version", "general", "fast", "fast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.apply("AgentVersion", "acme", "bot-v1", version(func(s *v1alpha1.AgentVersionSpec) { s.Runtime.Executor = tc.agent }))
			h.newRun("r1", func(s *v1alpha1.RunSpec) { s.ExecutorHint = tc.run })
			h.tick()
			spec, err := h.exec.Spec(h.oneCell(1))
			if err != nil || spec.Lane != tc.want {
				t.Fatalf("lane = %q, err %v, want %q", spec.Lane, err, tc.want)
			}
		})
	}
}

func TestHeartbeatRefreshesTheRunToken(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	h.clock.advance(29 * time.Minute)
	if resp := d.mustHeartbeat(1, ""); resp.IdentityToken != "" {
		t.Fatal("refreshed too early")
	}
	h.clock.advance(2 * time.Minute)
	resp := d.mustHeartbeat(2, "")
	if resp.IdentityToken == "" || resp.IdentityToken == d.token {
		t.Fatal("no new token")
	}
	d.token = resp.IdentityToken
	d.mustHeartbeat(3, "")
}

func TestDroneInputIsChecked(t *testing.T) {
	h, d := started(t)
	d.mustBootstrap()
	_, err := d.heartbeat(-1, "")
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = d.heartbeat(1, strings.Repeat("x", 1025))
	wantCode(t, err, connect.CodeInvalidArgument)
	wantCode(t, d.finish(cancelled, "x"), connect.CodeInvalidArgument)
	wantCode(t, d.finish(running, "x"), connect.CodeInvalidArgument)
	long := finishRequest(d, succeeded, "x")
	long.Message = strings.Repeat("x", 4097)
	_, err = call(d, d.client().Finish, long)
	wantCode(t, err, connect.CodeInvalidArgument)
	wantCode(t, d.finish(succeeded, strings.Repeat("x", 1<<20)), connect.CodeResourceExhausted)
	if s := h.expect("r1", running, 1); s.Steps != 0 || s.Checkpoint != "" {
		t.Fatalf("status = %v", s)
	}
}

func TestConditions(t *testing.T) {
	s := &v1alpha1.RunStatus{}
	now := time.Now()
	runs.SetCondition(s, "A", "one", now)
	runs.SetCondition(s, "A", "two", now.Add(time.Second))
	if len(s.Conditions) != 1 || runs.Condition(s, "A").Reason != "two" || !runs.Since(s, "A").Equal(now.Add(time.Second)) || !runs.Since(s, "B").IsZero() {
		t.Fatalf("conditions = %v", s.Conditions)
	}
}

// A second Bootstrap that completes after the first one passed its early
// check, but before it claimed the attempt, must leave one winner. Timing
// alone rarely produces this order, so it is forced.
func TestBootstrapClaimIsRechecked(t *testing.T) {
	h, d := started(t)
	second := *d
	var secondErr error
	var once sync.Once
	h.store.refuseWrite = func(r store.Resource) error {
		if strings.Contains(string(r.Status), "bootstrappedAttempt") {
			once.Do(func() {
				h.store.mu.Lock()
				h.store.refuseWrite = nil
				h.store.mu.Unlock()
				_, secondErr = second.bootstrap()
			})
		}
		return nil
	}
	_, firstErr := d.bootstrap()
	if secondErr != nil {
		t.Fatalf("the bootstrap that claimed first failed: %v", secondErr)
	}
	wantCode(t, firstErr, connect.CodeFailedPrecondition)
}

// A Run whose Drone bootstrapped, but whose Cell vanished before its handle
// was recorded, needs a new attempt. A new Cell for the same attempt could
// not bootstrap.
func TestRunningRunWhoseUnrecordedCellVanishedIsLost(t *testing.T) {
	h := newHarness(t)
	h.apply("AgentVersion", "acme", "bot-v1", version())
	h.newRun("r1")
	h.store.refuseWrite = func(r store.Resource) error {
		if strings.Contains(string(r.Status), "cellRef") {
			return errBoom
		}
		return nil
	}
	h.tick()
	d := h.droneIn("r1", 1)
	d.mustBootstrap()
	h.store.refuseWrite = nil
	if err := h.exec.Executor.Destroy(context.Background(), d.cell); err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.expect("r1", scheduling, 2)
	if h.exec.provisions != 1 {
		t.Fatalf("provisions = %d, want no second Cell for attempt 1", h.exec.provisions)
	}
}
