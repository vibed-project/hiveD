package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// The tools the Keeper serves itself: spawn_run, wait_run and AGENT Tools.
// They go through the same record as an MCP call, so a Run's tool calls are
// all kept and replayed the same way. What differs is that they are
// idempotent: a child Run is named from the call that starts it, and waiting
// only reads.

// childNameBytes is how many bytes of the call's hash go into a child's name.
const childNameBytes = 8

// localGrant resolves a BUILTIN or AGENT Tool into a granted tool. It returns
// false for a Tool the Keeper does not serve and for a Run that is a child:
// only a Run without a parent may start or wait for Runs.
func (b *Broker) localGrant(r *runs.Run, name string, tool *v1alpha1.Tool) (granted, bool) {
	if r.Spec.GetParentRunRef() != "" {
		return granted{}, false
	}
	if !modelName.MatchString(name) {
		b.log.Warn("tool broker: tool name is not usable by a model", "tool", name)
		return granted{}, false
	}
	switch tool.GetSpec().GetType() {
	case v1alpha1.ToolType_TOOL_TYPE_BUILTIN:
		switch tool.GetSpec().GetBuiltin() {
		case BuiltinSpawnRun:
			return granted{name: name, kind: grantSpawn, tool: tool}, true
		case BuiltinWaitRun:
			return granted{name: name, kind: grantWait, tool: tool}, true
		}
		b.log.Warn("tool broker: unknown built-in tool", "tool", name, "builtin", tool.GetSpec().GetBuiltin())
	case v1alpha1.ToolType_TOOL_TYPE_AGENT:
		return granted{name: name, kind: grantAgent, tool: tool, agent: tool.GetSpec().GetAgentRef()}, true
	}
	return granted{}, false
}

// dropUselessSpawn leaves out spawn_run when no AGENT Tool says which Agents
// it may start.
func dropUselessSpawn(gs []granted) []granted {
	if len(agentsOf(gs)) > 0 {
		return gs
	}
	out := gs[:0]
	for _, g := range gs {
		if g.kind != grantSpawn {
			out = append(out, g)
		}
	}
	return out
}

// agentsOf lists the Agents the AGENT Tools of a Run name, without repeats.
func agentsOf(gs []granted) []string {
	var out []string
	seen := map[string]bool{}
	for _, g := range gs {
		if g.kind == grantAgent && !seen[g.agent] {
			seen[g.agent] = true
			out = append(out, g.agent)
		}
	}
	return out
}

// localDescriptor is what the model sees of a tool the Keeper serves.
func localDescriptor(g granted, gs []granted) *v1alpha1.ToolDescriptor {
	input := map[string]any{"type": "object", "description": "The input of the child Run."}
	var desc string
	var schema map[string]any
	switch g.kind {
	case grantSpawn:
		agents := []any{}
		for _, a := range agentsOf(gs) {
			agents = append(agents, a)
		}
		desc = "Start a child Run of one of the listed Agents and return its name. " +
			"The child runs on its own; use the wait tool to get its result."
		schema = map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent": map[string]any{"type": "string", "enum": agents},
				"input": input,
			},
			"required": []any{"agent"},
		}
	case grantWait:
		desc = "Wait for a child Run you started and return its phase and, once it has finished, its result. " +
			"If it has not finished, done is false: ask again."
		schema = map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run":             map[string]any{"type": "string", "description": "The name returned when the child was started."},
				"timeout_seconds": map[string]any{"type": "integer", "description": "How long to wait before answering that it is still running."},
			},
			"required": []any{"run"},
		}
	default: // grantAgent
		desc = truncateUTF8(g.tool.GetSpec().GetDescription(), maxDescriptionLen)
		if desc == "" {
			desc = "Start a child Run of the Agent " + g.agent + " and return its name."
		}
		schema = map[string]any{"type": "object", "properties": map[string]any{"input": input}}
	}
	s, err := structpb.NewStruct(schema)
	if err != nil {
		// The schemas above are constants; this cannot happen.
		panic("broker: " + err.Error())
	}
	return &v1alpha1.ToolDescriptor{Name: g.name, Description: desc, InputSchema: s, Repeatable: g.kind == grantWait}
}

// checkLocal says why a call to a tool the Keeper serves is refused, or
// returns "". spawn_run may only start an Agent that an AGENT Tool names.
func checkLocal(g *granted, gs []granted, args map[string]any) string {
	if g.kind != grantSpawn {
		return ""
	}
	agent, _ := args["agent"].(string)
	if agent == "" {
		return "" // the call itself says what is missing
	}
	for _, a := range agentsOf(gs) {
		if a == agent {
			return ""
		}
	}
	return fmt.Sprintf("this AgentVersion does not declare a tool that starts the Agent %q", agent)
}

// runLocal serves a call to a tool the Keeper serves. The returned content is
// what the model sees; an error means the Keeper could not do it, and nothing
// is recorded as answered.
func (b *Broker) runLocal(ctx context.Context, r *runs.Run, g *granted, gs []granted, m *v1alpha1.CallToolRequest, args map[string]any) (map[string]any, bool, error) {
	switch g.kind {
	case grantSpawn:
		agent, _ := args["agent"].(string)
		if agent == "" {
			return errorContent("invalid_arguments", "agent is required"), true, nil
		}
		return b.spawn(ctx, r, agent, args["input"], m.GetStep(), m.GetCallId())
	case grantAgent:
		return b.spawn(ctx, r, g.agent, args["input"], m.GetStep(), m.GetCallId())
	case grantWait:
		name, _ := args["run"].(string)
		if name == "" {
			return errorContent("invalid_arguments", "run is required"), true, nil
		}
		wait := b.cfg.WaitMax
		if v, ok := args["timeout_seconds"].(float64); ok && v >= 0 {
			wait = min(time.Duration(v*float64(time.Second)), b.cfg.WaitMax)
		}
		return b.wait(ctx, r, name, wait)
	}
	return nil, false, errors.New("unknown local tool")
}

// childName derives the name of the child a call starts, so the same call
// always names the same Run.
func childName(r *runs.Run, step int64, callID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", r.Resource.UID, step, callID)))
	suffix := hex.EncodeToString(sum[:childNameBytes])
	parent := r.Resource.Name
	const room = 253 - 1 - 2*childNameBytes
	if len(parent) > room {
		parent = strings.TrimRight(parent[:room], "-.")
	}
	return parent + "-" + suffix
}

// spawn starts a child Run of the Agent and returns its name. It does not wait.
func (b *Broker) spawn(ctx context.Context, r *runs.Run, agent string, input any, step int64, callID string) (map[string]any, bool, error) {
	var in *structpb.Struct
	switch v := input.(type) {
	case nil:
	case map[string]any:
		s, err := structpb.NewStruct(v)
		if err != nil {
			return errorContent("invalid_arguments", "input cannot be encoded"), true, nil
		}
		in = s
	default:
		return errorContent("invalid_arguments", "input must be an object"), true, nil
	}

	colony, parent := r.Resource.Colony, r.Resource.Name
	name := childName(r, step, callID)
	started := map[string]any{"run": name, "agent": agent, "phase": phaseName(v1alpha1.RunPhase_RUN_PHASE_PENDING)}

	// Counting and creating are one step, or concurrent calls could both see
	// room for one more.
	b.spawnMu.Lock()
	defer b.spawnMu.Unlock()

	if existing, err := runs.Get(ctx, b.resources, colony, name); err == nil {
		// The call ran before and stopped before it was recorded.
		if existing.Spec.GetParentRunRef() != parent || existing.Spec.GetAgentRef() != agent {
			return nil, false, fmt.Errorf("the Run %q exists but is not the child this call starts", name)
		}
		return started, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, false, fmt.Errorf("look for child: %w", err)
	}

	children, err := b.resources.List(ctx, runs.Kind, store.ListOptions{
		Colony: colony, LabelSelector: map[string]string{runs.ParentLabel: parent}, PageSize: store.MaxPageSize,
	})
	if err != nil {
		return nil, false, fmt.Errorf("count children: %w", err)
	}
	limit := b.cfg.MaxChildren
	if c := policy.MaxChildren(r.Status.GetPolicy()); c > 0 && c < limit {
		limit = c
	}
	if len(children.Items) >= limit {
		return errorContent("too_many_children",
			fmt.Sprintf("this Run has started %d child Runs, the most it may start", len(children.Items))), true, nil
	}
	if _, err := b.resources.Get(ctx, "Agent", colony, agent); errors.Is(err, store.ErrNotFound) {
		return errorContent("agent_not_found", fmt.Sprintf("the Agent %q does not exist", agent)), true, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("get Agent: %w", err)
	}

	child, err := runs.New(colony, name, &v1alpha1.RunSpec{AgentRef: agent, Input: in, ParentRunRef: parent},
		map[string]string{runs.ParentLabel: parent}, r.OnBehalfOf())
	if err != nil {
		return nil, false, err
	}
	var none int64
	if _, err := b.resources.Apply(ctx, child, &none); err != nil {
		return nil, false, fmt.Errorf("create child: %w", err)
	}
	return started, false, nil
}

// wait returns the state of a child Run, waiting up to d for it to finish.
func (b *Broker) wait(ctx context.Context, r *runs.Run, name string, d time.Duration) (map[string]any, bool, error) {
	colony, parent := r.Resource.Colony, r.Resource.Name
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	poll := time.NewTicker(b.cfg.WaitPoll)
	defer poll.Stop()
	for {
		child, err := runs.Get(ctx, b.resources, colony, name)
		// A Run that is not this Run's child looks the same as one that does
		// not exist, so a Run cannot probe for others.
		if errors.Is(err, store.ErrNotFound) || (err == nil && child.Spec.GetParentRunRef() != parent) {
			return errorContent("not_your_child", fmt.Sprintf("%q is not a child Run of this Run", name)), true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("get child: %w", err)
		}
		if runs.Terminal(child.Status.GetPhase()) {
			out := map[string]any{"run": name, "phase": phaseName(child.Status.GetPhase()), "done": true}
			if msg := child.Status.GetMessage(); msg != "" {
				out["message"] = msg
			}
			if res := child.Status.GetResult(); res != nil {
				out["result"] = res.AsMap()
			}
			return out, false, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-deadline.C:
			return map[string]any{"run": name, "phase": phaseName(child.Status.GetPhase()), "done": false}, false, nil
		case <-poll.C:
		}
	}
}

func phaseName(p v1alpha1.RunPhase) string {
	return strings.ToLower(strings.TrimPrefix(p.String(), "RUN_PHASE_"))
}
