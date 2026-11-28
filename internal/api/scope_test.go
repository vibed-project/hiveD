package api

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

func boundCtx(colony string) context.Context {
	return identity.WithPrincipal(context.Background(), identity.Principal{Subject: "svc", Colony: colony})
}

// twoColonies seeds acme and other, each with Agent "bot", Run "run-1"
// and an MCP Tool "echo".
func twoColonies(t *testing.T) *store.MemoryStore {
	t.Helper()
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme", "other"}, "bot")
	for _, c := range []string{"acme", "other"} {
		if _, err := NewRunHandler(s).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyRunRequest{
			Object: &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: c, Name: "run-1"}, Spec: &v1alpha1.RunSpec{AgentRef: "bot"}},
		})); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		if _, err := NewToolHandler(s).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyToolRequest{
			Object: &v1alpha1.Tool{Metadata: &v1alpha1.ObjectMeta{Colony: c, Name: "echo"},
				Spec: &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_MCP, Endpoint: "http://echo/mcp"}},
		})); err != nil {
			t.Fatalf("seed tool: %v", err)
		}
	}
	return s
}

func TestList_UnscopedPrincipalMustNameColony(t *testing.T) {
	s := twoColonies(t)
	ctx := devCtx()
	calls := map[string]func() error{
		"agents": func() error {
			_, err := NewAgentHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListAgentsRequest{}))
			return err
		},
		"agentversions": func() error {
			_, err := NewAgentVersionHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListAgentVersionsRequest{}))
			return err
		},
		"runs": func() error {
			_, err := NewRunHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListRunsRequest{Options: &v1alpha1.ListOptions{}}))
			return err
		},
		"tools": func() error {
			_, err := NewToolHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListToolsRequest{}))
			return err
		},
		"events": func() error {
			_, err := NewEventHandler(s, s).List(ctx, connect.NewRequest(&v1alpha1.ListEventsRequest{Run: "run-1"}))
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("err = %v, want CodeInvalidArgument (no cross-colony list)", err)
			}
		})
	}

	// An explicit colony still works and returns only that colony.
	res, err := NewToolHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListToolsRequest{Options: &v1alpha1.ListOptions{Colony: "acme"}}))
	if err != nil {
		t.Fatalf("List(acme): %v", err)
	}
	if len(res.Msg.Items) != 1 || res.Msg.Items[0].Metadata.Colony != "acme" {
		t.Fatalf("List(acme) = %+v, want exactly acme's tool", res.Msg.Items)
	}
}

func TestColonyBoundPrincipal(t *testing.T) {
	s := twoColonies(t)
	ctx := boundCtx("acme")

	// Empty colony defaults to the principal's own.
	res, err := NewRunHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListRunsRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.Msg.Items) != 1 || res.Msg.Items[0].Metadata.Colony != "acme" {
		t.Fatalf("List = %d items, want only acme's run", len(res.Msg.Items))
	}

	denied := map[string]func() error{
		"list other": func() error {
			_, err := NewRunHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListRunsRequest{Options: &v1alpha1.ListOptions{Colony: "other"}}))
			return err
		},
		"get other": func() error {
			_, err := NewAgentHandler(s).Get(ctx, connect.NewRequest(&v1alpha1.GetAgentRequest{Colony: "other", Name: "bot"}))
			return err
		},
		"apply into other": func() error {
			_, err := NewAgentHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentRequest{
				Object: &v1alpha1.Agent{Metadata: &v1alpha1.ObjectMeta{Colony: "other", Name: "evil"}},
			}))
			return err
		},
		"events of other": func() error {
			_, err := NewEventHandler(s, s).List(ctx, connect.NewRequest(&v1alpha1.ListEventsRequest{Colony: "other", Run: "run-1"}))
			return err
		},
		"append to other": func() error {
			_, err := NewEventHandler(s, s).Append(ctx, connect.NewRequest(&v1alpha1.AppendEventRequest{
				Object: &v1alpha1.Event{Colony: "other", Run: "run-1", Type: "X"},
			}))
			return err
		},
		"get other colony": func() error {
			_, err := NewColonyHandler(s).Get(ctx, connect.NewRequest(&v1alpha1.GetColonyRequest{Name: "other"}))
			return err
		},
		"apply other colony": func() error {
			_, err := NewColonyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyColonyRequest{
				Object: &v1alpha1.Colony{Metadata: &v1alpha1.ObjectMeta{Name: "other"}},
			}))
			return err
		},
	}
	for name, call := range denied {
		t.Run(name, func(t *testing.T) {
			if err := call(); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("err = %v, want CodePermissionDenied", err)
			}
		})
	}

	// An Apply without a colony lands in the principal's own.
	a, err := NewAgentHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentRequest{
		Object: &v1alpha1.Agent{Metadata: &v1alpha1.ObjectMeta{Name: "helper"}},
	}))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if a.Msg.Metadata.Colony != "acme" {
		t.Fatalf("Colony = %q, want acme", a.Msg.Metadata.Colony)
	}

	// Colony List shows only the principal's own Colony.
	cl, err := NewColonyHandler(s).List(ctx, connect.NewRequest(&v1alpha1.ListColoniesRequest{}))
	if err != nil {
		t.Fatalf("List colonies: %v", err)
	}
	if len(cl.Msg.Items) != 1 || cl.Msg.Items[0].Metadata.Name != "acme" {
		t.Fatalf("List colonies = %d items, want only acme", len(cl.Msg.Items))
	}
}

func TestNoPrincipalIsUnauthenticated(t *testing.T) {
	s := twoColonies(t)
	_, err := NewAgentHandler(s).List(context.Background(), connect.NewRequest(&v1alpha1.ListAgentsRequest{
		Options: &v1alpha1.ListOptions{Colony: "acme"},
	}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("err = %v, want CodeUnauthenticated", err)
	}
	_, err = NewColonyHandler(s).Get(context.Background(), connect.NewRequest(&v1alpha1.GetColonyRequest{Name: "acme"}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("colony Get err = %v, want CodeUnauthenticated", err)
	}
}

func TestWritesRequireExistingReferences(t *testing.T) {
	s := twoColonies(t)
	ctx := devCtx()
	tests := map[string]func() error{
		"agent in missing colony": func() error {
			_, err := NewAgentHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentRequest{
				Object: &v1alpha1.Agent{Metadata: &v1alpha1.ObjectMeta{Colony: "nope", Name: "bot"}},
			}))
			return err
		},
		"agentversion of missing agent": func() error {
			_, err := NewAgentVersionHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{
				Object: &v1alpha1.AgentVersion{Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "ghost-v1"},
					Spec: &v1alpha1.AgentVersionSpec{Agent: "ghost", Version: "v1"}},
			}))
			return err
		},
		"run of missing agent": func() error {
			_, err := NewRunHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyRunRequest{
				Object: &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "run-2"}, Spec: &v1alpha1.RunSpec{AgentRef: "ghost"}},
			}))
			return err
		},
		"agent tool of missing agent": func() error {
			_, err := NewToolHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyToolRequest{
				Object: &v1alpha1.Tool{Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "delegate"},
					Spec: &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_AGENT, AgentRef: "ghost"}},
			}))
			return err
		},
		"event of missing run": func() error {
			_, err := NewEventHandler(s, s).Append(ctx, connect.NewRequest(&v1alpha1.AppendEventRequest{
				Object: &v1alpha1.Event{Colony: "acme", Run: "ghost-run", Type: "X"},
			}))
			return err
		},
		"run referencing an agent of another colony": func() error {
			// "bot" exists in acme and other but not in third: references
			// resolve inside the Run's own colony only.
			seed(t, s, []string{"third"})
			_, err := NewRunHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyRunRequest{
				Object: &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: "third", Name: "run-1"}, Spec: &v1alpha1.RunSpec{AgentRef: "bot"}},
			}))
			return err
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			if err := call(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("err = %v, want CodeFailedPrecondition", err)
			}
		})
	}
}

func TestNamesAreValidated(t *testing.T) {
	s := twoColonies(t)
	ctx := devCtx()
	for _, bad := range []string{"Acme", "a/b", "../x", "-lead", "trail-", "has space", "x\n"} {
		t.Run(bad, func(t *testing.T) {
			_, err := NewColonyHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyColonyRequest{
				Object: &v1alpha1.Colony{Metadata: &v1alpha1.ObjectMeta{Name: bad}},
			}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("colony %q: err = %v, want CodeInvalidArgument", bad, err)
			}
			_, err = NewAgentHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentRequest{
				Object: &v1alpha1.Agent{Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: bad}},
			}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("agent %q: err = %v, want CodeInvalidArgument", bad, err)
			}
		})
	}
	for _, ok := range []string{"acme", "bot-v1", "v1.2.3", "a"} {
		if err := validateName("metadata.name", ok); err != nil {
			t.Fatalf("validateName(%q) = %v, want ok", ok, err)
		}
	}
}
