package cmd

import (
	"context"
	"fmt"
	"io"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

func newLogsCmd() *cobra.Command {
	var follow bool
	c := &cobra.Command{
		Use:   "logs <run>",
		Short: "Print the output of a Run's Cells, every attempt in order.",
		Long: "Print the output of a Run's Cells, oldest attempt first. A line on stderr marks\n" +
			"where each attempt starts. With --follow, keep printing across new attempts\n" +
			"until the Run is finished.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return printLogs(cmd.Context(), runClient(), flags.colony, args[0], follow, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	c.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing until the Run is finished")
	return c
}

// printLogs writes the Cells' output to out and a marker for each attempt to
// marks, so that out holds only what the Cells printed.
func printLogs(ctx context.Context, client v1alpha1connect.RunServiceClient, colony, run string, follow bool, out, marks io.Writer) error {
	stream, err := client.Logs(ctx, connect.NewRequest(&v1alpha1.RunLogsRequest{Colony: colony, Name: run, Follow: follow}))
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()

	var (
		attempt int32
		ref     string
		lastNL  = true // whether the output so far ends a line
	)
	for stream.Receive() {
		chunk := stream.Msg()
		if chunk.GetAttempt() != attempt || chunk.GetCellRef() != ref {
			attempt, ref = chunk.GetAttempt(), chunk.GetCellRef()
			if !lastNL {
				// Do not glue the next attempt onto an unfinished line.
				if _, err := io.WriteString(out, "\n"); err != nil {
					return err
				}
				lastNL = true
			}
			if _, err := fmt.Fprintf(marks, "==> attempt %d (cell %s) <==\n", attempt, ref); err != nil {
				return err
			}
		}
		if data := chunk.GetData(); len(data) > 0 {
			if _, err := out.Write(data); err != nil {
				return err
			}
			lastNL = data[len(data)-1] == '\n'
		}
	}
	if err := stream.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}
