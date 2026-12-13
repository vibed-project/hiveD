package api

import (
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/identity"
)

// Authorization is default deny: a procedure missing from rules is refused for
// every caller (ADR-0002). This file decides which kind of caller may use a
// procedure, and confines Cell credentials to their own Run. Colony scoping
// for operators is separate and lives in scope.go.
//
// It runs in the interceptor so that a handler cannot forget it.

// runRef is the Run a request claims to act on.
type runRef struct {
	colony, run string
	// attempt is nil for messages that do not carry one.
	attempt *int32
}

type rule struct {
	kinds []identity.Kind
	// own extracts the Run a unary request acts on. It is required for every
	// procedure a Cell credential may call, and that Run must be the
	// credential's own.
	own func(msg any) (runRef, error)
}

var operatorOnly = rule{kinds: []identity.Kind{identity.KindOperator}}

// droneEventTypes are the Event types ADR-0005 lets a Drone emit. The others
// carry the Keeper's view of a Run, so code in a Cell must not forge them.
var droneEventTypes = map[string]bool{
	"RunStarted":      true,
	"RunResumed":      true,
	"ModelCalled":     true,
	"RunCheckpointed": true,
	"RunFinished":     true,
}

var rules = map[string]rule{
	v1alpha1connect.ColonyServiceApplyProcedure: operatorOnly,
	v1alpha1connect.ColonyServiceGetProcedure:   operatorOnly,
	v1alpha1connect.ColonyServiceListProcedure:  operatorOnly,
	v1alpha1connect.ColonyServiceWatchProcedure: operatorOnly,

	v1alpha1connect.AgentServiceApplyProcedure: operatorOnly,
	v1alpha1connect.AgentServiceGetProcedure:   operatorOnly,
	v1alpha1connect.AgentServiceListProcedure:  operatorOnly,
	v1alpha1connect.AgentServiceWatchProcedure: operatorOnly,

	v1alpha1connect.AgentVersionServiceApplyProcedure: operatorOnly,
	v1alpha1connect.AgentVersionServiceGetProcedure:   operatorOnly,
	v1alpha1connect.AgentVersionServiceListProcedure:  operatorOnly,
	v1alpha1connect.AgentVersionServiceWatchProcedure: operatorOnly,

	v1alpha1connect.RunServiceApplyProcedure: operatorOnly,
	v1alpha1connect.RunServiceGetProcedure:   operatorOnly,
	v1alpha1connect.RunServiceListProcedure:  operatorOnly,
	v1alpha1connect.RunServiceWatchProcedure: operatorOnly,
	v1alpha1connect.RunServiceLogsProcedure:  operatorOnly,

	v1alpha1connect.ToolServiceApplyProcedure: operatorOnly,
	v1alpha1connect.ToolServiceGetProcedure:   operatorOnly,
	v1alpha1connect.ToolServiceListProcedure:  operatorOnly,
	v1alpha1connect.ToolServiceWatchProcedure: operatorOnly,

	v1alpha1connect.PolicyServiceApplyProcedure: operatorOnly,
	v1alpha1connect.PolicyServiceGetProcedure:   operatorOnly,
	v1alpha1connect.PolicyServiceListProcedure:  operatorOnly,
	v1alpha1connect.PolicyServiceWatchProcedure: operatorOnly,

	// No Run may decide a call, its own or another's (ADR-0009).
	v1alpha1connect.ApprovalServiceGetProcedure:    operatorOnly,
	v1alpha1connect.ApprovalServiceListProcedure:   operatorOnly,
	v1alpha1connect.ApprovalServiceDecideProcedure: operatorOnly,

	v1alpha1connect.EventServiceListProcedure:  operatorOnly,
	v1alpha1connect.EventServiceWatchProcedure: operatorOnly,
	v1alpha1connect.EventServiceAppendProcedure: {
		kinds: []identity.Kind{identity.KindRun},
		own:   ownEvent,
	},

	v1alpha1connect.DroneServiceBootstrapProcedure: {
		kinds: []identity.Kind{identity.KindBootstrap},
		own: ownAttempt(func(m *v1alpha1.BootstrapRequest) (string, string, int32) {
			return m.GetColony(), m.GetRun(), m.GetAttempt()
		}),
	},
	v1alpha1connect.DroneServiceHeartbeatProcedure: {
		kinds: []identity.Kind{identity.KindRun},
		own: ownAttempt(func(m *v1alpha1.HeartbeatRequest) (string, string, int32) {
			return m.GetColony(), m.GetRun(), m.GetAttempt()
		}),
	},
	v1alpha1connect.DroneServiceFinishProcedure: {
		kinds: []identity.Kind{identity.KindRun},
		own: ownAttempt(func(m *v1alpha1.FinishRequest) (string, string, int32) {
			return m.GetColony(), m.GetRun(), m.GetAttempt()
		}),
	},
	v1alpha1connect.ToolBrokerServiceCallToolProcedure: {
		kinds: []identity.Kind{identity.KindRun},
		own: ownAttempt(func(m *v1alpha1.CallToolRequest) (string, string, int32) {
			return m.GetColony(), m.GetRun(), m.GetAttempt()
		}),
	},
	v1alpha1connect.ToolBrokerServiceListRunToolsProcedure: {
		kinds: []identity.Kind{identity.KindRun},
		own: func(msg any) (runRef, error) {
			m, ok := msg.(*v1alpha1.ListRunToolsRequest)
			if !ok {
				return runRef{}, errUnexpectedMessage(msg)
			}
			return runRef{colony: m.GetColony(), run: m.GetRun()}, nil
		},
	},
}

func ownAttempt[T any](fields func(*T) (colony, run string, attempt int32)) func(any) (runRef, error) {
	return func(msg any) (runRef, error) {
		m, ok := msg.(*T)
		if !ok {
			return runRef{}, errUnexpectedMessage(msg)
		}
		colony, run, attempt := fields(m)
		return runRef{colony: colony, run: run, attempt: &attempt}, nil
	}
}

func ownEvent(msg any) (runRef, error) {
	m, ok := msg.(*v1alpha1.AppendEventRequest)
	if !ok {
		return runRef{}, errUnexpectedMessage(msg)
	}
	e := m.GetObject()
	if !droneEventTypes[e.GetType()] {
		return runRef{}, permissionDenied(fmt.Sprintf("api: a Run may not emit Event type %q", e.GetType()))
	}
	ref := runRef{colony: e.GetColony(), run: e.GetRun()}
	// The Event message has no attempt field; ADR-0005 puts it in the payload.
	// When it is there, it must not name another attempt.
	if v, present := e.GetPayload().GetFields()["attempt"]; present {
		n := v.GetNumberValue()
		attempt := int32(n)
		if float64(attempt) != n {
			return runRef{}, permissionDenied("api: Event payload attempt is not a valid attempt number")
		}
		ref.attempt = &attempt
	}
	return ref, nil
}

func errUnexpectedMessage(msg any) error {
	return connect.NewError(connect.CodeInternal, fmt.Errorf("api: unexpected request message %T", msg))
}

func permissionDenied(msg string) error {
	return connect.NewError(connect.CodePermissionDenied, errors.New(msg))
}

// authorizeKind checks that p's kind may call procedure at all.
func authorizeKind(p identity.Principal, procedure string) (rule, error) {
	r, ok := rules[procedure]
	if !ok {
		return rule{}, permissionDenied("api: no authorization rule for " + procedure)
	}
	if p.Kind == identity.KindInsecureDev || slices.Contains(r.kinds, p.Kind) {
		return r, nil
	}
	return rule{}, permissionDenied(fmt.Sprintf("api: a %q credential may not call %s", p.Kind, procedure))
}

// isCellKind reports whether a credential belongs to code inside a Cell.
func isCellKind(k identity.Kind) bool {
	return k == identity.KindRun || k == identity.KindBootstrap
}

// authorizeUnary checks the caller's kind and, for a Cell credential, that the
// request acts on the credential's own Run and attempt. Whether that attempt
// is still the Run's current one is for the handler to check against the
// stored Run.
func authorizeUnary(p identity.Principal, procedure string, msg any) error {
	r, err := authorizeKind(p, procedure)
	if err != nil {
		return err
	}
	if !isCellKind(p.Kind) {
		return nil
	}
	if r.own == nil {
		return permissionDenied("api: " + procedure + " cannot be bound to a Run")
	}
	ref, err := r.own(msg)
	if err != nil {
		return err
	}
	if p.Run == "" || p.Colony == "" || ref.run != p.Run || ref.colony != p.Colony {
		return permissionDenied("api: credential is for another Run")
	}
	if ref.attempt != nil && *ref.attempt != p.Attempt {
		return permissionDenied("api: credential is for another attempt")
	}
	return nil
}

// authorizeStream is authorizeUnary for streaming RPCs. Their request is not
// available to the interceptor, so no Cell credential may open one.
func authorizeStream(p identity.Principal, procedure string) error {
	if _, err := authorizeKind(p, procedure); err != nil {
		return err
	}
	if isCellKind(p.Kind) {
		return permissionDenied("api: " + procedure + " is not available to a Run")
	}
	return nil
}
