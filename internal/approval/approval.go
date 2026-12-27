// Package approval decides and expires the tool calls Policies hold for a
// person (ADR-0009), and keeps a Run's phase in step with them: a Run with a
// pending Approval is WAITING_FOR_APPROVAL, and returns to RUNNING when it
// has none. The Tool Broker, the Approval API and the Scheduler share it, so
// every decision appends its Event and settles the phase the same way.
package approval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// Keeper is who decides an Approval that expires.
const Keeper = "hived-keeper"

// Reasons for an expired Approval.
const (
	ReasonDeadline = "expired: no decision by the deadline"
	ReasonRunEnded = "expired: the Run ended"
)

// Desk records decisions on Approvals.
type Desk struct {
	resources store.ResourceStore
	approvals store.ApprovalStore
	events    store.EventStore
	now       func() time.Time
	log       *slog.Logger
}

// New returns a Desk. now and log may be nil.
func New(resources store.ResourceStore, approvals store.ApprovalStore, es store.EventStore, now func() time.Time, log *slog.Logger) *Desk {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &Desk{resources: resources, approvals: approvals, events: es, now: now, log: log}
}

// Now is the Desk's clock.
func (d *Desk) Now() time.Time { return d.now() }

// Decide moves a pending Approval to state, appends ApprovalDecided and
// settles the Run's phase. An Approval that is no longer pending is returned
// as it is, with store.ErrConflict.
func (d *Desk) Decide(ctx context.Context, colony, name string, state store.ApprovalState, by store.Decider, reason string) (store.Approval, error) {
	a, err := d.approvals.DecideApproval(ctx, colony, name, state, by, reason, d.now())
	if err != nil {
		return a, err
	}
	e := events.ApprovalDecided(events.Ref{Colony: a.Colony, Run: a.Run}, a.Attempt, a.CallID, a.Name, string(a.State), store.Decider{Subject: a.DecidedBy, Issuer: a.DecidedByIss}, a.Reason)
	if _, err := d.events.Append(context.WithoutCancel(ctx), e); err != nil {
		d.log.Warn("approval: append ApprovalDecided", "colony", a.Colony, "approval", a.Name, "error", err)
	}
	if _, err := d.Sync(ctx, a.Colony, a.Run, a.RunUID); err != nil {
		// The next ask of the Run, or the Scheduler, settles it.
		d.log.Warn("approval: settle run phase", "colony", a.Colony, "run", a.Run, "error", err)
	}
	return a, nil
}

// ExpireIfDue expires a, if it is pending and its deadline has passed, and
// returns it as it is afterwards.
func (d *Desk) ExpireIfDue(ctx context.Context, a store.Approval) (store.Approval, error) {
	if a.State != store.ApprovalPending || d.now().Before(a.Deadline) {
		return a, nil
	}
	got, err := d.Decide(ctx, a.Colony, a.Name, store.ApprovalExpired, store.Decider{Subject: Keeper}, ReasonDeadline)
	if errors.Is(err, store.ErrConflict) {
		// Decided meanwhile: that decision stands.
		return got, nil
	}
	return got, err
}

// Expire expires a Run's pending Approvals whose deadline has passed, or all
// of them when the Run has ended, and says how many it expired.
func (d *Desk) Expire(ctx context.Context, runUID string, ended bool) (int, error) {
	pending, err := d.approvals.PendingApprovals(ctx, runUID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range pending {
		if !ended && d.now().Before(a.Deadline) {
			continue
		}
		reason := ReasonDeadline
		if ended {
			reason = ReasonRunEnded
		}
		_, err := d.Decide(ctx, a.Colony, a.Name, store.ApprovalExpired, store.Decider{Subject: Keeper}, reason)
		if errors.Is(err, store.ErrConflict) {
			continue // decided meanwhile
		}
		if err != nil {
			return n, fmt.Errorf("approval: expire %s: %w", a.Name, err)
		}
		n++
	}
	return n, nil
}

var errUnchanged = errors.New("approval: phase unchanged")

// Sync sets an active Run's phase from its pending Approvals:
// WAITING_FOR_APPROVAL while it has one, RUNNING when it has none, and says
// whether it changed it. A Run in any other phase, or a newer Run of the same
// name, is left alone.
func (d *Desk) Sync(ctx context.Context, colony, run, runUID string) (bool, error) {
	open, err := d.approvals.OpenApprovals(ctx, runUID)
	if err != nil {
		return false, err
	}
	want := v1alpha1.RunPhase_RUN_PHASE_RUNNING
	if open > 0 {
		want = v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL
	}
	_, err = runs.Update(ctx, d.resources, colony, run, func(r *runs.Run) error {
		if r.Resource.UID != runUID || !runs.Active(r.Status.Phase) || r.Status.Phase == want {
			return errUnchanged
		}
		r.Status.Phase = want
		return nil
	})
	if errors.Is(err, errUnchanged) || errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
