// Package events builds the Events the Keeper writes about a Run (ADR-0005).
// There is one constructor per type, so a type name is never spelled where an
// Event is emitted. Payloads are summaries and carry no user content.
package events

import (
	"encoding/json"
	"time"

	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// Keeper-emitted types. A Run credential may not append any of them.
const (
	TypeRunScheduled    = "RunScheduled"
	TypeCellProvisioned = "CellProvisioned"
	TypeCellLost        = "CellLost"
	TypeRunTimedOut     = "RunTimedOut"
	TypeRunCancelled    = "RunCancelled"
	// TypeToolCalled is written by the Tool Broker, not by a Drone, so that a
	// Cell cannot invent or hide tool calls in the log.
	TypeToolCalled = "ToolCalled"
	// TypePolicyDenied records that a Policy refused something (ADR-0009).
	TypePolicyDenied = "PolicyDenied"
	// TypeApprovalRequested and TypeApprovalDecided record a tool call held
	// for an Approval, and its decision (ADR-0009).
	TypeApprovalRequested = "ApprovalRequested"
	TypeApprovalDecided   = "ApprovalDecided"
)

// Drone-emitted types. RunFinished is the only one accepted after a Run has
// finished.
const (
	TypeRunStarted      = "RunStarted"
	TypeRunResumed      = "RunResumed"
	TypeModelCalled     = "ModelCalled"
	TypeRunCheckpointed = "RunCheckpointed"
	TypeRunFinished     = "RunFinished"
)

// Ref names the Run an Event is about.
type Ref struct {
	Colony string
	Run    string
}

// RunScheduled records that a Run left PENDING.
// onBehalfOf, the person the Run acts for, is left out when it is nobody.
func RunScheduled(r Ref, agentVersion, executor string, attempt int32, onBehalfOf identity.Person) store.Event {
	p := map[string]any{"agent_version": agentVersion, "executor": executor, "attempt": attempt}
	if !onBehalfOf.IsZero() {
		p["on_behalf_of"], p["on_behalf_of_iss"] = onBehalfOf.Subject, onBehalfOf.Issuer
	}
	return event(r, TypeRunScheduled, p)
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

// ToolCalled records that a Tool Broker call returned. outcome is completed
// (the tool answered, perhaps with an error of its own), failed (the call was
// not sent, or the server rejected it), unknown (it may have run) or denied.
// Arguments and results are not in it (ADR-0005).
func ToolCalled(r Ref, attempt int32, step int64, callID, tool, outcome string, isError, replayed bool, latencyMS int64) store.Event {
	return event(r, TypeToolCalled, map[string]any{
		"attempt": attempt, "step": step, "call_id": callID, "tool": tool, "outcome": outcome,
		"is_error": isError, "replayed": replayed, "latency_ms": latencyMS,
	})
}

// Things a Policy can refuse, for PolicyDenied.
const (
	DeniedTool   = "tool"
	DeniedModel  = "model"
	DeniedLimit  = "limit"
	DeniedEgress = "egress"
)

// PolicyDenied records that a Policy refused a tool, a model, a limit or an
// egress host. what is one of the Denied constants, subject names what was
// refused (a tool, a model, a limit field or a host), and reason is the
// Policy's reason. policy is empty when no Policy allowed egress. Arguments
// are not in it.
func PolicyDenied(r Ref, attempt int32, what, subject, policy, reason string) store.Event {
	return event(r, TypePolicyDenied, map[string]any{
		"attempt": attempt, "what": what, "subject": subject, "policy": policy, "reason": reason,
	})
}

// ApprovalRequested records that a Policy holds a tool call for a person to
// decide. The arguments are not in it; the Approval holds them.
func ApprovalRequested(r Ref, attempt int32, step int64, callID, approval, tool, riskClass, policy string, deadline time.Time) store.Event {
	return event(r, TypeApprovalRequested, map[string]any{
		"attempt": attempt, "step": step, "call_id": callID, "approval": approval, "tool": tool,
		"risk_class": riskClass, "policy": policy, "deadline": deadline.UTC().Format(time.RFC3339),
	})
}

// ApprovalDecided records the decision on an Approval: approved, denied or
// expired, who decided, and why.
// A person is named by decided_by (their OIDC subject) and decided_by_iss
// (their issuer); an operator token or the Keeper by decided_by alone.
func ApprovalDecided(r Ref, attempt int32, callID, approval, decision string, by store.Decider, reason string) store.Event {
	p := map[string]any{
		"attempt": attempt, "call_id": callID, "approval": approval, "decision": decision,
		"decided_by": by.Subject, "reason": reason,
	}
	if by.Issuer != "" {
		p["decided_by_iss"] = by.Issuer
	}
	return event(r, TypeApprovalDecided, p)
}

func event(r Ref, kind string, payload map[string]any) store.Event {
	// The payloads above are strings and integers, which always encode.
	b, err := json.Marshal(payload)
	if err != nil {
		panic("events: " + err.Error())
	}
	return store.Event{Colony: r.Colony, Run: r.Run, Type: kind, Payload: b}
}
