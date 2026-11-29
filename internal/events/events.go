// Package events builds the Events the Keeper writes about a Run (ADR-0005).
// There is one constructor per type, so a type name is never spelled where an
// Event is emitted. Payloads are summaries and carry no user content.
package events

import (
	"encoding/json"

	"github.com/vibed-project/hiveD/internal/store"
)

// Keeper-emitted types. A Run credential may not append any of them.
const (
	TypeRunScheduled    = "RunScheduled"
	TypeCellProvisioned = "CellProvisioned"
	TypeCellLost        = "CellLost"
	TypeRunTimedOut     = "RunTimedOut"
	TypeRunCancelled    = "RunCancelled"
)

// Drone-emitted types. RunFinished is the only one accepted after a Run has
// finished.
const (
	TypeRunStarted      = "RunStarted"
	TypeRunResumed      = "RunResumed"
	TypeModelCalled     = "ModelCalled"
	TypeToolCalled      = "ToolCalled"
	TypeRunCheckpointed = "RunCheckpointed"
	TypeRunFinished     = "RunFinished"
)

// Ref names the Run an Event is about.
type Ref struct {
	Colony string
	Run    string
}

// RunScheduled records that a Run left PENDING.
func RunScheduled(r Ref, agentVersion, executor string, attempt int32) store.Event {
	return event(r, TypeRunScheduled, map[string]any{"agent_version": agentVersion, "executor": executor, "attempt": attempt})
}

// CellProvisioned records that an Executor returned a Cell.
func CellProvisioned(r Ref, cellRef string, attempt int32) store.Event {
	return event(r, TypeCellProvisioned, map[string]any{"cell_ref": cellRef, "attempt": attempt})
}

// CellLost records that an attempt ended without Finish.
func CellLost(r Ref, cellRef string, attempt int32, reason string) store.Event {
	return event(r, TypeCellLost, map[string]any{"cell_ref": cellRef, "attempt": attempt, "reason": reason})
}

// RunTimedOut records that the Run's time limit elapsed.
func RunTimedOut(r Ref, attempt int32, step int64) store.Event {
	return event(r, TypeRunTimedOut, map[string]any{"attempt": attempt, "step": step})
}

// RunCancelled records that spec.cancel was honoured.
func RunCancelled(r Ref, attempt int32, step int64) store.Event {
	return event(r, TypeRunCancelled, map[string]any{"attempt": attempt, "step": step})
}

func event(r Ref, kind string, payload map[string]any) store.Event {
	// The payloads above are strings and integers, which always encode.
	b, err := json.Marshal(payload)
	if err != nil {
		panic("events: " + err.Error())
	}
	return store.Event{Colony: r.Colony, Run: r.Run, Type: kind, Payload: b}
}
