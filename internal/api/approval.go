package api

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/approval"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// maxApprovalReasonLen bounds the reason an operator gives. The model sees it
// when a call is denied.
const maxApprovalReasonLen = 1024

// ApprovalHandler serves ApprovalService: the tool calls Policies hold for a
// person to decide (ADR-0009). Only operators reach it (authz.go), within
// their Colony.
type ApprovalHandler struct {
	resources store.ResourceStore
	approvals store.ApprovalStore
	desk      *approval.Desk
}

// NewApprovalHandler returns an ApprovalHandler.
func NewApprovalHandler(rs store.ResourceStore, as store.ApprovalStore, es store.EventStore) *ApprovalHandler {
	return &ApprovalHandler{resources: rs, approvals: as, desk: approval.New(rs, as, es, nil, nil)}
}

var approvalStates = map[v1alpha1.ApprovalState]store.ApprovalState{
	v1alpha1.ApprovalState_APPROVAL_STATE_PENDING:  store.ApprovalPending,
	v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED: store.ApprovalApproved,
	v1alpha1.ApprovalState_APPROVAL_STATE_DENIED:   store.ApprovalDenied,
	v1alpha1.ApprovalState_APPROVAL_STATE_EXPIRED:  store.ApprovalExpired,
}

func approvalStateToProto(s store.ApprovalState) v1alpha1.ApprovalState {
	for k, v := range approvalStates {
		if v == s {
			return k
		}
	}
	return v1alpha1.ApprovalState_APPROVAL_STATE_UNSPECIFIED
}

func approvalToProto(a store.Approval) (*v1alpha1.Approval, error) {
	args := &structpb.Struct{}
	if len(a.Arguments) > 0 {
		if err := args.UnmarshalJSON(a.Arguments); err != nil {
			return nil, fmt.Errorf("api: approval %s: decode arguments: %w", a.Name, err)
		}
	}
	return &v1alpha1.Approval{
		Name: a.Name, Colony: a.Colony, Run: a.Run, Attempt: a.Attempt, Step: a.Step, CallId: a.CallID,
		Tool: a.Tool, RiskClass: a.RiskClass, Policy: a.Policy, Arguments: args,
		State: approvalStateToProto(a.State), RequestedAt: toTimestamp(a.RequestedAt),
		Deadline: toTimestamp(a.Deadline), DecidedBy: a.DecidedBy, DecidedByIss: a.DecidedByIss, DecidedAt: toTimestamp(a.DecidedAt),
		Reason: a.Reason,
	}, nil
}

func approvalResponse(a store.Approval) (*connect.Response[v1alpha1.Approval], error) {
	out, err := approvalToProto(a)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(out), nil
}

func (h *ApprovalHandler) Get(ctx context.Context, req *connect.Request[v1alpha1.GetApprovalRequest]) (*connect.Response[v1alpha1.Approval], error) {
	colony, err := scopeColony(ctx, req.Msg.GetColony())
	if err != nil {
		return nil, err
	}
	if err := validateName("name", req.Msg.GetName()); err != nil {
		return nil, err
	}
	a, err := h.approvals.GetApproval(ctx, colony, req.Msg.GetName())
	if err != nil {
		return nil, mapStoreErr(err)
	}
	return approvalResponse(a)
}

func (h *ApprovalHandler) List(ctx context.Context, req *connect.Request[v1alpha1.ListApprovalsRequest]) (*connect.Response[v1alpha1.ListApprovalsResponse], error) {
	m := req.Msg
	colony, err := scopeColony(ctx, m.GetColony())
	if err != nil {
		return nil, err
	}
	if m.GetRun() != "" {
		if err := validateName("run", m.GetRun()); err != nil {
			return nil, err
		}
	}
	q := store.ApprovalQuery{Colony: colony, Run: m.GetRun(), PageSize: m.GetPageSize(), PageToken: m.GetPageToken()}
	if m.GetState() != v1alpha1.ApprovalState_APPROVAL_STATE_UNSPECIFIED {
		st, ok := approvalStates[m.GetState()]
		if !ok {
			return nil, invalidArgument("api: unknown approval state")
		}
		q.State = st
	}
	items, next, err := h.approvals.ListApprovals(ctx, q)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out := &v1alpha1.ListApprovalsResponse{NextPageToken: next}
	for _, a := range items {
		p, err := approvalToProto(a)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		out.Items = append(out.Items, p)
	}
	return connect.NewResponse(out), nil
}

// decider names who decides: a signed-in person by issuer and subject, else
// the subject of the operator's credential.
func decider(ctx context.Context) store.Decider {
	p, _ := identity.PrincipalFromContext(ctx)
	if !p.Person.IsZero() {
		return store.Decider{Subject: p.Person.Subject, Issuer: p.Person.Issuer}
	}
	if p.Subject != "" {
		return store.Decider{Subject: p.Subject}
	}
	return store.Decider{Subject: string(p.Kind)}
}

func (h *ApprovalHandler) Decide(ctx context.Context, req *connect.Request[v1alpha1.DecideApprovalRequest]) (*connect.Response[v1alpha1.Approval], error) {
	m := req.Msg
	colony, err := scopeColony(ctx, m.GetColony())
	if err != nil {
		return nil, err
	}
	if err := validateName("name", m.GetName()); err != nil {
		return nil, err
	}
	var decision store.ApprovalState
	switch m.GetDecision() {
	case v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED:
		decision = store.ApprovalApproved
	case v1alpha1.ApprovalState_APPROVAL_STATE_DENIED:
		decision = store.ApprovalDenied
	default:
		return nil, invalidArgument("api: decision must be APPROVAL_STATE_APPROVED or APPROVAL_STATE_DENIED")
	}
	if len(m.GetReason()) > maxApprovalReasonLen {
		return nil, invalidArgument(fmt.Sprintf("api: reason is longer than %d bytes", maxApprovalReasonLen))
	}

	a, err := h.approvals.GetApproval(ctx, colony, m.GetName())
	if err != nil {
		return nil, mapStoreErr(err)
	}
	if a.State == store.ApprovalPending {
		if a, err = h.expireIfStale(ctx, a); err != nil {
			return nil, err
		}
	}
	if a.State == store.ApprovalPending {
		a, err = h.desk.Decide(ctx, colony, a.Name, decision, decider(ctx), m.GetReason())
		if err != nil && !errors.Is(err, store.ErrConflict) {
			return nil, mapStoreErr(err)
		}
	}
	switch {
	case a.State == decision && (err == nil || a.Reason == m.GetReason()):
		// Decided now, or the same decision again.
		return approvalResponse(a)
	case a.State == store.ApprovalExpired:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("api: the Approval %s has expired (%s)", a.Name, a.Reason))
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("api: the Approval %s is already %s", a.Name, a.State))
	}
}

// expireIfStale expires a pending Approval that can no longer be decided:
// its deadline has passed, or its Run has ended.
func (h *ApprovalHandler) expireIfStale(ctx context.Context, a store.Approval) (store.Approval, error) {
	r, err := runs.Get(ctx, h.resources, a.Colony, a.Run)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return a, mapStoreErr(err)
	}
	if err != nil || r.Resource.UID != a.RunUID || runs.Terminal(r.Status.Phase) {
		got, derr := h.desk.Decide(ctx, a.Colony, a.Name, store.ApprovalExpired, store.Decider{Subject: approval.Keeper}, approval.ReasonRunEnded)
		if derr != nil && !errors.Is(derr, store.ErrConflict) {
			return a, mapStoreErr(derr)
		}
		return got, nil
	}
	got, err := h.desk.ExpireIfDue(ctx, a)
	if err != nil {
		return a, mapStoreErr(err)
	}
	return got, nil
}
