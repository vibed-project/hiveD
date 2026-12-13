package cmd

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

func newApplyCmd() *cobra.Command {
	var file string
	c := &cobra.Command{
		Use:   "apply -f FILE|DIR|-",
		Short: "Create or update resources from a manifest (apiVersion/kind/metadata/spec).",
		RunE: func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return fmt.Errorf("-f is required")
			}
			manifests, err := readManifests(file)
			if err != nil {
				return err
			}
			if len(manifests) == 0 {
				return fmt.Errorf("%s: no manifests found", file)
			}
			for i, m := range manifests {
				if err := applyOneWithTimeout(cmd.Context(), m); err != nil {
					// Report what already landed. Apply is not atomic, so a
					// failure halfway through used to leave the caller with
					// no idea which documents had been applied.
					if i > 0 {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
							"applied %d of %d document(s) before this failure; %d not attempted\n",
							i, len(manifests), len(manifests)-i-1)
					}
					// m.String() names the resource; it never includes the
					// document body, which carries instructions and config.
					return fmt.Errorf("%s: %w", m, err)
				}
			}
			return nil
		},
	}
	c.Flags().StringVarP(&file, "filename", "f", "", "manifest file, directory, or - for stdin")
	return c
}

// Unknown fields are an error: a typo like `dispalyName` used to be silently
// dropped and apply would happily create a resource with an empty spec and
// exit 0. kubectl rejects these too.
var unmarshalOpts = protojson.UnmarshalOptions{DiscardUnknown: false}

// applyOneWithTimeout bounds each document individually: a 100-document
// manifest should not fail because the whole apply took longer than one
// request's --timeout.
func applyOneWithTimeout(ctx context.Context, m manifest) error {
	ctx, cancel := commandContext(ctx)
	defer cancel()
	return applyOne(ctx, m)
}

func applyOne(ctx context.Context, m manifest) error {
	switch m.Kind {
	case "Colony":
		obj := &v1alpha1.Colony{}
		if err := unmarshalOpts.Unmarshal(m.JSON, obj); err != nil {
			return err
		}
		resp, err := colonyClient().Apply(ctx, connect.NewRequest(&v1alpha1.ApplyColonyRequest{Object: obj}))
		if err != nil {
			return err
		}
		return printObject(resp.Msg)

	case "Agent":
		obj := &v1alpha1.Agent{}
		if err := unmarshalOpts.Unmarshal(m.JSON, obj); err != nil {
			return err
		}
		resp, err := agentClient().Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentRequest{Object: obj}))
		if err != nil {
			return err
		}
		return printObject(resp.Msg)

	case "AgentVersion":
		obj := &v1alpha1.AgentVersion{}
		if err := unmarshalOpts.Unmarshal(m.JSON, obj); err != nil {
			return err
		}
		resp, err := agentVersionClient().Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{Object: obj}))
		if err != nil {
			return err
		}
		return printObject(resp.Msg)

	case "Run":
		obj := &v1alpha1.Run{}
		if err := unmarshalOpts.Unmarshal(m.JSON, obj); err != nil {
			return err
		}
		resp, err := runClient().Apply(ctx, connect.NewRequest(&v1alpha1.ApplyRunRequest{Object: obj}))
		if err != nil {
			return err
		}
		return printObject(resp.Msg)

	case "Tool":
		obj := &v1alpha1.Tool{}
		if err := unmarshalOpts.Unmarshal(m.JSON, obj); err != nil {
			return err
		}
		resp, err := toolClient().Apply(ctx, connect.NewRequest(&v1alpha1.ApplyToolRequest{Object: obj}))
		if err != nil {
			return err
		}
		return printObject(resp.Msg)

	case "Policy":
		obj := &v1alpha1.Policy{}
		if err := unmarshalOpts.Unmarshal(m.JSON, obj); err != nil {
			return err
		}
		resp, err := policyClient().Apply(ctx, connect.NewRequest(&v1alpha1.ApplyPolicyRequest{Object: obj}))
		if err != nil {
			return err
		}
		return printObject(resp.Msg)

	default:
		return fmt.Errorf("unknown kind %q (want Colony, Agent, AgentVersion, Run, Tool, or Policy)", m.Kind)
	}
}
