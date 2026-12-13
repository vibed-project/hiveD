package cmd

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

// scriptedApprovals records the decisions it is sent.
type scriptedApprovals struct {
	v1alpha1connect.UnimplementedApprovalServiceHandler
	got []*v1alpha1.DecideApprovalRequest
}

func (s *scriptedApprovals) Decide(_ context.Context, req *connect.Request[v1alpha1.DecideApprovalRequest]) (*connect.Response[v1alpha1.Approval], error) {
	s.got = append(s.got, req.Msg)
	return connect.NewResponse(&v1alpha1.Approval{
		Name: req.Msg.GetName(), Colony: "acme", Run: "r1", Tool: "bank__pay", State: req.Msg.GetDecision(),
	}), nil
}

func TestApproveSendsTheDecision(t *testing.T) {
	h := &scriptedApprovals{}
	_, handler := v1alpha1connect.NewApprovalServiceHandler(h)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	saved := flags
	t.Cleanup(func() { flags = saved })
	flags.server, flags.output, flags.colony = srv.URL, "table", "acme"

	for _, tc := range []struct {
		args []string
		want v1alpha1.ApprovalState
		out  string
	}{
		{[]string{"ap-1"}, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "ap-1 approved: bank__pay in Run r1\n"},
		{[]string{"ap-2", "--deny", "--reason", "not today"}, v1alpha1.ApprovalState_APPROVAL_STATE_DENIED, "ap-2 denied: bank__pay in Run r1\n"},
	} {
		cmd := newApproveCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(tc.args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if out.String() != tc.out {
			t.Fatalf("%v printed %q, want %q", tc.args, out.String(), tc.out)
		}
		last := h.got[len(h.got)-1]
		if last.GetDecision() != tc.want || last.GetColony() != "acme" || last.GetName() != tc.args[0] {
			t.Fatalf("%v sent %v", tc.args, last)
		}
		if strings.Contains(strings.Join(tc.args, " "), "--reason") && last.GetReason() != "not today" {
			t.Fatalf("reason = %q", last.GetReason())
		}
	}
}

func TestApprovalsAreAKindForGetOnly(t *testing.T) {
	for _, alias := range []string{"approval", "approvals", "ap"} {
		if k, err := resolveKind(alias); err != nil || k != "Approval" {
			t.Fatalf("%s: %q, %v", alias, k, err)
		}
	}
}
