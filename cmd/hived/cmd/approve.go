package cmd

import (
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

func newApproveCmd() *cobra.Command {
	var (
		deny   bool
		reason string
	)
	cmd := &cobra.Command{
		Use:   "approve <approval>",
		Short: "Approve, or with --deny deny, a tool call a Policy holds for a decision.",
		Long: `Approve or deny a tool call that a Policy holds for a person to decide.

An approved call is sent once, the next time the Run asks for it. A denied
call is not sent, and the model is told it was denied, with --reason if
given. List the calls waiting for a decision with: hived get approvals`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			decision := v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED
			if deny {
				decision = v1alpha1.ApprovalState_APPROVAL_STATE_DENIED
			}
			ctx, cancel := commandContext(cmd.Context())
			defer cancel()
			resp, err := approvalClient().Decide(ctx, connect.NewRequest(&v1alpha1.DecideApprovalRequest{
				Colony: flags.colony, Name: args[0], Decision: decision, Reason: reason,
			}))
			if err != nil {
				return err
			}
			if flags.output != "table" {
				return printObject(resp.Msg)
			}
			a := resp.Msg
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s in Run %s\n", a.GetName(), approvalState(a.GetState()), a.GetTool(), a.GetRun())
			return err
		},
	}
	cmd.Flags().BoolVar(&deny, "deny", false, "deny the call instead of approving it")
	cmd.Flags().StringVar(&reason, "reason", "", "why; a denied call's model sees it")
	return cmd
}

// approvalState is the lower-case name of a state, as in the docs.
func approvalState(s v1alpha1.ApprovalState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "APPROVAL_STATE_"))
}

func listApprovals(cmd *cobra.Command) error {
	ctx, cancel := commandContext(cmd.Context())
	defer cancel()
	resp, err := approvalClient().List(ctx, connect.NewRequest(&v1alpha1.ListApprovalsRequest{Colony: flags.colony}))
	if err != nil {
		return err
	}
	if flags.output != "table" {
		items := make([]proto.Message, 0, len(resp.Msg.Items))
		for _, item := range resp.Msg.Items {
			items = append(items, item)
		}
		return printObjects(items)
	}
	rows := make([][]string, 0, len(resp.Msg.Items))
	for _, a := range resp.Msg.Items {
		deadline := ""
		if a.GetState() == v1alpha1.ApprovalState_APPROVAL_STATE_PENDING {
			deadline = a.GetDeadline().AsTime().Local().Format(time.DateTime)
		}
		rows = append(rows, []string{a.GetColony(), a.GetName(), a.GetRun(), a.GetTool(), a.GetPolicy(),
			approvalState(a.GetState()), deadline})
	}
	printTable([]string{"COLONY", "NAME", "RUN", "TOOL", "POLICY", "STATE", "DEADLINE"}, rows)
	return nil
}
