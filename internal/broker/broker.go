// Package broker is the Tool Broker: the only part of hiveD that contacts a
// tool server (ADR-0007). A Run's Cell sends a name and arguments; the Broker
// checks them against the AgentVersion the Run was scheduled with, sends the
// call, and records what happened.
//
// A call is sent at most once. It is recorded before it is sent, a repeat of
// the same call returns what was recorded, and a call that may have run but
// has no answer is reported as an unknown outcome, never sent again.
package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/approval"
	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

const (
	// DefaultCallTimeout bounds one tool call. After it, the outcome is unknown.
	DefaultCallTimeout = 60 * time.Second
	// DefaultListTimeout bounds listing the tools of one server.
	DefaultListTimeout = 15 * time.Second
	// DefaultMaxResultBytes bounds a tool's answer as it is returned and stored.
	DefaultMaxResultBytes = 256 << 10
	// DefaultMaxChildren is how many child Runs one Run may start in all.
	DefaultMaxChildren = 8
	// DefaultWaitMax bounds one wait_run call. The Cell asks again while it
	// heartbeats, so a long wait is several calls.
	DefaultWaitMax = 20 * time.Second
	// DefaultWaitPoll is how often wait_run looks at the child.
	DefaultWaitPoll = 500 * time.Millisecond

	maxCallIDLen      = 128
	maxToolNameLen    = 128
	maxDescriptionLen = 2048
	maxSchemaBytes    = 16 << 10

	// nameSeparator joins a Tool's name and an MCP tool's name into the name
	// the model sees.
	nameSeparator = "__"

	// ConfigTools is the ToolRef.config key that lists the MCP tools an
	// AgentVersion may call on a server, separated by commas.
	ConfigTools = "tools"
)

// Outcome says how a call ended, for the ToolCalled Event.
const (
	outcomeCompleted = "completed"
	outcomeUnknown   = "unknown"
	outcomeDenied    = "denied"
	outcomeFailed    = "failed"
)

// Config tunes a Broker.
type Config struct {
	// Endpoints lists the tool servers the Broker may contact.
	Endpoints Allowlist
	// Credentials says which credentials a Tool's spec.credential may pick,
	// and for which servers. The zero value allows only a Run token for the
	// Tool's own audience.
	Credentials Credentials
	// Issuer mints Run tokens for tool servers. Nil, a Tool that asks for one
	// is refused.
	Issuer RunTokenIssuer
	// CallTimeout, ListTimeout and MaxResultBytes default to the constants
	// above when zero.
	CallTimeout    time.Duration
	ListTimeout    time.Duration
	MaxResultBytes int
	// MaxChildren, WaitMax and WaitPoll tune spawn_run and wait_run and
	// default to the constants above when zero.
	MaxChildren int
	WaitMax     time.Duration
	WaitPoll    time.Duration
	// Authorizer decides which tools a Run is offered and may call. Nil
	// means authz.Local: the Run's effective Policy alone, with no network
	// call.
	Authorizer authz.Authorizer
	// Now may be nil.
	Now func() time.Time
}

// CallStore keeps call records and the Approvals that hold some of them.
type CallStore interface {
	store.ToolCallStore
	store.ApprovalStore
}

// Broker implements ToolBrokerService.
type Broker struct {
	cfg       Config
	resources store.ResourceStore
	calls     CallStore
	events    store.EventStore
	servers   ToolServer
	desk      *approval.Desk
	log       *slog.Logger

	mu       sync.Mutex
	inFlight map[callKey]bool

	// spawnMu makes "count the children, then create one" a single step, so
	// that concurrent spawns cannot pass the cap. It assumes one Keeper
	// replica, as the in-flight claims do.
	spawnMu sync.Mutex
}

type callKey struct {
	run    string
	step   int64
	callID string
}

// New returns a Broker.
func New(cfg Config, resources store.ResourceStore, calls CallStore, es store.EventStore, servers ToolServer, log *slog.Logger) *Broker {
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = DefaultCallTimeout
	}
	if cfg.ListTimeout <= 0 {
		cfg.ListTimeout = DefaultListTimeout
	}
	if cfg.MaxResultBytes <= 0 {
		cfg.MaxResultBytes = DefaultMaxResultBytes
	}
	if cfg.MaxChildren <= 0 {
		cfg.MaxChildren = DefaultMaxChildren
	}
	if cfg.WaitMax <= 0 {
		cfg.WaitMax = DefaultWaitMax
	}
	if cfg.WaitPoll <= 0 {
		cfg.WaitPoll = DefaultWaitPoll
	}
	if cfg.Authorizer == nil {
		cfg.Authorizer = authz.Local{}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &Broker{cfg: cfg, resources: resources, calls: calls, events: es, servers: servers, log: log,
		desk: approval.New(resources, calls, es, cfg.Now, log), inFlight: map[callKey]bool{}}
}

func denied(msg string) error {
	return connect.NewError(connect.CodePermissionDenied, errors.New("broker: "+msg))
}

func invalid(msg string) error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New("broker: "+msg))
}

// principal returns the caller, who must hold a Run token for the Run the
// request names. The interceptor has checked the request against the token;
// this is a second check because the Broker acts for the Run.
func principal(ctx context.Context, colony, run string) (identity.Principal, error) {
	p, ok := identity.PrincipalFromContext(ctx)
	if !ok || p.Kind != identity.KindRun || p.Run == "" || p.Colony == "" || p.Attempt < 1 {
		return identity.Principal{}, denied("only a Run token may use tools")
	}
	if p.Colony != colony || p.Run != run {
		return identity.Principal{}, denied("credential is for another Run")
	}
	return p, nil
}

// activeRun loads the Run and checks that the attempt may still act. A Run
// waiting for an Approval still acts: it asks about the held call.
func (b *Broker) activeRun(ctx context.Context, p identity.Principal) (*runs.Run, error) {
	r, err := runs.Get(ctx, b.resources, p.Colony, p.Run)
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("broker: this attempt is not the Run's current, running one"))
	}
	if err != nil {
		b.log.Error("tool broker: load run", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
	}
	s := r.Status
	if s.Attempt != p.Attempt || s.BootstrappedAttempt != p.Attempt || !runs.Active(s.Phase) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("broker: this attempt is not the Run's current, running one"))
	}
	if r.Spec.GetCancel() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("broker: the Run is cancelled"))
	}
	return r, nil
}

// grantKind says what serves a tool.
type grantKind int

const (
	// grantMCP is a tool of an MCP server.
	grantMCP grantKind = iota
	// grantSpawn is the built-in spawn_run.
	grantSpawn
	// grantWait is the built-in wait_run.
	grantWait
	// grantAgent is an AGENT Tool: calling it starts a child Run of its Agent.
	grantAgent
)

// local reports whether the Keeper serves the tool itself, without contacting
// a tool server.
func (k grantKind) local() bool { return k != grantMCP }

// granted is one tool a Run may call.
type granted struct {
	// name is what the model calls it.
	name string
	kind grantKind
	// tool is the registered Tool, and remote the tool's name on its server.
	tool   *v1alpha1.Tool
	remote string
	// agent is the Agent an AGENT Tool starts.
	agent string
}

// policyTool is the tool as a Policy sees it.
func (g *granted) policyTool() policy.Tool {
	return policy.Tool{Name: g.tool.GetMetadata().GetName(), ServerTool: g.remote, RiskClass: g.tool.GetSpec().GetRiskClass()}
}

// Names of the built-in tools, as spec.builtin of a BUILTIN Tool.
const (
	BuiltinSpawnRun = "spawn_run"
	BuiltinWaitRun  = "wait_run"
)

var modelName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// grants resolves the tools the Run's AgentVersion declares. The model-facing
// name of an MCP tool is <tool>__<remote name>; a built-in or AGENT Tool is
// called by the name of its Tool. A Run that is itself a child gets no tool
// that starts or waits for Runs, which keeps the tree one level deep.
//
// Tools the Run's effective policy denies are left out, and returned in
// refused by model-facing name, so that a call to one can be reported.
//
// az decides: the Broker's Authorizer when the tools are offered, Local when
// a call only needs the list, so that a PDP is asked about the one tool
// called rather than every tool.
func (b *Broker) grants(ctx context.Context, r *runs.Run, az authz.Authorizer) (gs []granted, refused map[string]*policy.Denial, err error) {
	all, err := b.declared(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	reqs := make([]authz.Request, len(all))
	for i, g := range all {
		reqs[i] = authz.ToolRequest(runSubject(r), authz.ActionToolList, r.Resource.Colony, g.policyTool(), r.Status.GetPolicy())
	}
	decisions := az.EvaluateAll(ctx, reqs)
	for i, g := range all {
		if d := decisions[i].Denial; d != nil {
			if refused == nil {
				refused = map[string]*policy.Denial{}
			}
			refused[g.name] = d
			continue
		}
		gs = append(gs, g)
	}
	// spawn_run is useful only with an AGENT Tool the policy still allows.
	return dropUselessSpawn(gs), refused, nil
}

// runSubject is the Run as an authorization subject.
func runSubject(r *runs.Run) authz.Subject {
	return authz.RunSubject(r.Resource.Colony, r.Resource.Name, r.Spec.GetAgentRef(), r.Status.GetAgentVersionRef(),
		r.Status.GetAttempt(), r.OnBehalfOf())
}

// declared is every tool the AgentVersion declares, before any Policy.
func (b *Broker) declared(ctx context.Context, r *runs.Run) ([]granted, error) {
	res, err := b.resources.Get(ctx, "AgentVersion", r.Resource.Colony, r.Status.AgentVersionRef)
	if err != nil {
		return nil, fmt.Errorf("get AgentVersion: %w", err)
	}
	spec := &v1alpha1.AgentVersionSpec{}
	if err := protojson.Unmarshal(res.Spec, spec); err != nil {
		return nil, fmt.Errorf("decode AgentVersion: %w", err)
	}
	var out []granted
	seen := map[string]bool{}
	for _, ref := range spec.GetTools() {
		tr, err := b.resources.Get(ctx, "Tool", r.Resource.Colony, ref.GetName())
		if errors.Is(err, store.ErrNotFound) {
			b.log.Warn("tool broker: AgentVersion names a Tool that does not exist",
				"colony", r.Resource.Colony, "run", r.Resource.Name, "tool", ref.GetName())
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get Tool %q: %w", ref.GetName(), err)
		}
		tool := &v1alpha1.Tool{Spec: &v1alpha1.ToolSpec{}}
		if err := protojson.Unmarshal(tr.Spec, tool.Spec); err != nil {
			return nil, fmt.Errorf("decode Tool %q: %w", ref.GetName(), err)
		}
		tool.Metadata = &v1alpha1.ObjectMeta{Name: tr.Name, Colony: tr.Colony}
		if tool.Spec.GetType() != v1alpha1.ToolType_TOOL_TYPE_MCP {
			g, ok := b.localGrant(r, ref.GetName(), tool)
			if ok && !seen[g.name] {
				seen[g.name] = true
				out = append(out, g)
			}
			continue
		}
		for _, remote := range strings.Split(ref.GetConfig()[ConfigTools], ",") {
			remote = strings.TrimSpace(remote)
			if remote == "" {
				continue
			}
			name := ref.GetName() + nameSeparator + remote
			if !modelName.MatchString(name) {
				b.log.Warn("tool broker: tool name is not usable by a model", "tool", name)
				continue
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, granted{name: name, kind: grantMCP, tool: tool, remote: remote})
		}
	}
	return out, nil
}

func (b *Broker) ListRunTools(ctx context.Context, req *connect.Request[v1alpha1.ListRunToolsRequest]) (*connect.Response[v1alpha1.ListRunToolsResponse], error) {
	p, err := principal(ctx, req.Msg.GetColony(), req.Msg.GetRun())
	if err != nil {
		return nil, err
	}
	r, err := b.activeRun(ctx, p)
	if err != nil {
		return nil, err
	}
	gs, _, err := b.grants(ctx, r, b.cfg.Authorizer)
	if err != nil {
		b.log.Error("tool broker: resolve tools", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
	}

	// One listing per server, in the order the AgentVersion names them.
	listed := map[string]map[string]ServerTool{}
	var out []*v1alpha1.ToolDescriptor
	for _, g := range gs {
		if g.kind.local() {
			out = append(out, localDescriptor(g, gs))
			continue
		}
		endpoint := g.tool.GetSpec().GetEndpoint()
		if !b.cfg.Endpoints.Allows(endpoint) {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("broker: the endpoint of Tool %q is not allowed on this Keeper", g.tool.GetMetadata().GetName()))
		}
		// A server is listed once, unless its Tools carry their own credentials.
		key := endpoint
		if g.tool.GetSpec().GetCredential() != nil {
			key = endpoint + "\x00" + g.tool.GetMetadata().GetName()
		}
		byName, ok := listed[key]
		if !ok {
			cred, err := b.credential(p, r, g.tool)
			if err != nil {
				return nil, b.credentialError(p, &g, err)
			}
			lctx, cancel := context.WithTimeout(ctx, b.cfg.ListTimeout)
			tools, err := b.servers.ListTools(lctx, Target{Endpoint: endpoint, Credential: cred})
			cancel()
			if err != nil {
				b.log.Warn("tool broker: list tools", "tool", g.tool.GetMetadata().GetName(), "error", err)
				return nil, connect.NewError(connect.CodeUnavailable,
					fmt.Errorf("broker: Tool %q could not be reached", g.tool.GetMetadata().GetName()))
			}
			byName = map[string]ServerTool{}
			for _, t := range tools {
				byName[t.Name] = t
			}
			listed[key] = byName
		}
		st, ok := byName[g.remote]
		if !ok {
			b.log.Warn("tool broker: the server does not offer a tool the AgentVersion allows",
				"tool", g.tool.GetMetadata().GetName(), "remote", g.remote)
			continue
		}
		d, err := descriptor(g.name, st)
		if err != nil {
			b.log.Warn("tool broker: tool left out", "tool", g.name, "reason", err)
			continue
		}
		out = append(out, d)
	}
	return connect.NewResponse(&v1alpha1.ListRunToolsResponse{Tools: out}), nil
}

// credentialError reports a credential this Keeper will not send. The
// operator's log says why; the Run is told the Tool cannot be used here.
func (b *Broker) credentialError(p identity.Principal, g *granted, err error) error {
	var ce errCredential
	if errors.As(err, &ce) {
		b.log.Warn("tool broker: credential refused", "colony", p.Colony, "run", p.Run, "tool", g.tool.GetMetadata().GetName(), "reason", ce.msg)
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("broker: the credential of Tool %q is not allowed on this Keeper", g.tool.GetMetadata().GetName()))
	}
	b.log.Error("tool broker: credential", "colony", p.Colony, "run", p.Run, "tool", g.tool.GetMetadata().GetName(), "error", err)
	return connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
}

// descriptor builds what the model sees. The description and schema come from
// the tool server, which is not trusted: they are bounded, and a tool whose
// schema is not an object is left out.
func descriptor(name string, st ServerTool) (*v1alpha1.ToolDescriptor, error) {
	schema := st.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	raw, err := json.Marshal(schema)
	if err != nil || len(raw) > maxSchemaBytes {
		return nil, errors.New("input schema is invalid or too large")
	}
	if t, _ := schema["type"].(string); t != "object" {
		return nil, errors.New("input schema is not an object schema")
	}
	s, err := structpb.NewStruct(schema)
	if err != nil {
		return nil, fmt.Errorf("input schema: %w", err)
	}
	desc := st.Description
	if len(desc) > maxDescriptionLen {
		desc = truncateUTF8(desc, maxDescriptionLen)
	}
	return &v1alpha1.ToolDescriptor{Name: name, Description: desc, InputSchema: s}, nil
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// fingerprint identifies what a call asks for, so a call id reused for
// another call is noticed.
func fingerprint(name string, args map[string]any) (string, error) {
	b, err := json.Marshal(args) // map keys are sorted
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (b *Broker) claim(k callKey) (release func(), ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight[k] {
		return nil, false
	}
	b.inFlight[k] = true
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.inFlight, k)
	}, true
}

func (b *Broker) CallTool(ctx context.Context, req *connect.Request[v1alpha1.CallToolRequest]) (*connect.Response[v1alpha1.CallToolResponse], error) {
	m := req.Msg
	p, err := principal(ctx, m.GetColony(), m.GetRun())
	if err != nil {
		return nil, err
	}
	switch {
	case m.GetCallId() == "" || len(m.GetCallId()) > maxCallIDLen:
		return nil, invalid(fmt.Sprintf("call_id is required and at most %d bytes", maxCallIDLen))
	case m.GetStep() < 0:
		return nil, invalid("step must not be negative")
	case m.GetName() == "" || len(m.GetName()) > maxToolNameLen:
		return nil, invalid(fmt.Sprintf("name is required and at most %d bytes", maxToolNameLen))
	}
	args := map[string]any{}
	if m.GetArguments() != nil {
		args = m.GetArguments().AsMap()
	}
	r, err := b.activeRun(ctx, p)
	if err != nil {
		return nil, err
	}

	start := b.cfg.Now()
	ref := events.Ref{Colony: p.Colony, Run: p.Run}
	emit := func(outcome string, isError, replayed bool) {
		e := events.ToolCalled(ref, p.Attempt, m.GetStep(), m.GetCallId(), m.GetName(), outcome, isError, replayed,
			b.cfg.Now().Sub(start).Milliseconds())
		if _, err := b.events.Append(context.WithoutCancel(ctx), e); err != nil {
			b.log.Warn("tool broker: append ToolCalled", "colony", p.Colony, "run", p.Run, "error", err)
		}
	}

	gs, refused, err := b.grants(ctx, r, authz.Local{})
	if err != nil {
		b.log.Error("tool broker: resolve tools", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
	}
	if d := refused[m.GetName()]; d != nil {
		// Not offered, so the model asked for it anyway. Refused again here,
		// in case the list it saw was not this one (ADR-0009).
		emit(outcomeDenied, true, false)
		pd := events.PolicyDenied(ref, p.Attempt, events.DeniedTool, m.GetName(), d.Policy, d.Reason)
		if _, err := b.events.Append(context.WithoutCancel(ctx), pd); err != nil {
			b.log.Warn("tool broker: append PolicyDenied", "colony", p.Colony, "run", p.Run, "error", err)
		}
		return nil, denied(d.Error())
	}
	var g *granted
	for i := range gs {
		if gs[i].name == m.GetName() {
			g = &gs[i]
			break
		}
	}
	if g == nil {
		emit(outcomeDenied, true, false)
		return nil, denied(fmt.Sprintf("this AgentVersion does not declare the tool %q", m.GetName()))
	}
	// The decision for this call: the Policy's, narrowed by a PDP when one
	// is configured. Made before anything is recorded or sent.
	decision := b.cfg.Authorizer.Evaluate(ctx, authz.ToolRequest(runSubject(r), authz.ActionToolCall, r.Resource.Colony, g.policyTool(), r.Status.GetPolicy()))
	if d := decision.Denial; d != nil {
		emit(outcomeDenied, true, false)
		pd := events.PolicyDenied(ref, p.Attempt, events.DeniedTool, m.GetName(), d.Policy, d.Reason)
		if _, err := b.events.Append(context.WithoutCancel(ctx), pd); err != nil {
			b.log.Warn("tool broker: append PolicyDenied", "colony", p.Colony, "run", p.Run, "error", err)
		}
		return nil, denied(d.Error())
	}
	endpoint := g.tool.GetSpec().GetEndpoint()
	if g.kind.local() {
		if msg := checkLocal(g, gs, args); msg != "" {
			emit(outcomeDenied, true, false)
			return nil, denied(msg)
		}
	} else if !b.cfg.Endpoints.Allows(endpoint) {
		emit(outcomeDenied, true, false)
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("broker: the endpoint of Tool %q is not allowed on this Keeper", g.tool.GetMetadata().GetName()))
	} else if err := b.checkCredential(g.tool); err != nil {
		// Refused before the call is recorded, so fixing the configuration
		// lets the same call through.
		emit(outcomeDenied, true, false)
		return nil, b.credentialError(p, g, err)
	}
	fp, err := fingerprint(m.GetName(), args)
	if err != nil {
		return nil, invalid("arguments cannot be encoded")
	}

	// Claim the call before recording it, so that a repeat that arrives while
	// it runs sees it running. Whoever holds the claim and finds a record that
	// is still "started" knows nothing is running it: its Keeper stopped.
	key := callKey{r.Resource.UID, m.GetStep(), m.GetCallId()}
	release, ok := b.claim(key)
	if !ok {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("broker: this call is still running; ask again for its result"))
	}
	defer release()

	call := store.ToolCall{
		RunUID: r.Resource.UID, Step: m.GetStep(), CallID: m.GetCallId(),
		Colony: p.Colony, Run: p.Run, Attempt: p.Attempt, Tool: m.GetName(), Fingerprint: fp,
	}
	var (
		rec     store.ToolCall
		created bool
	)
	if gate := decision.Gate; gate != nil {
		// Held for a person: recorded, with what would be sent, and not sent.
		var a store.Approval
		rec, a, created, err = b.hold(ctx, p, g, call, args, gate)
		if err != nil {
			b.log.Error("tool broker: record held call", "colony", p.Colony, "run", p.Run, "error", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("broker: the call could not be recorded, so it was not sent"))
		}
		if created {
			return pendingResponse(a)
		}
	} else if rec, created, err = b.calls.BeginToolCall(ctx, call); err != nil {
		b.log.Error("tool broker: record call", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("broker: the call could not be recorded, so it was not sent"))
	}
	if !created && rec.State == store.ToolCallPending {
		return b.awaitApproval(ctx, r, g, gs, m, rec, fp, emit)
	}
	// A call the Keeper serves itself can be run again after a stop between
	// "started" and its answer, because it is idempotent: it names the child
	// Run from the call, and waiting only reads. A tool server's call cannot.
	rerun := g.kind.local() && !created && rec.State == store.ToolCallStarted && rec.Fingerprint == fp
	if !created && !rerun {
		return b.replay(ctx, rec, fp, emit)
	}
	return b.execute(ctx, r, g, gs, m, args, emit)
}

// execute sends a recorded, started call, or runs it when the Keeper serves
// it, and records and returns its answer.
func (b *Broker) execute(ctx context.Context, r *runs.Run, g *granted, gs []granted, m *v1alpha1.CallToolRequest,
	args map[string]any, emit func(string, bool, bool)) (*connect.Response[v1alpha1.CallToolResponse], error) {
	var (
		state   store.ToolCallState
		content map[string]any
		isError bool
		outcome string
	)
	if g.kind.local() {
		var lerr error
		content, isError, lerr = b.runLocal(ctx, r, g, gs, m, args)
		if lerr != nil {
			// Nothing was recorded as answered, so a repeat runs it again.
			if ctx.Err() != nil {
				return nil, connect.NewError(connect.CodeCanceled, errors.New("broker: the request ended"))
			}
			b.log.Error("tool broker: local tool", "colony", m.GetColony(), "run", m.GetRun(), "tool", m.GetName(), "error", lerr)
			return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
		}
		state, outcome = store.ToolCallCompleted, outcomeCompleted
		if isError {
			outcome = outcomeFailed
		}
	} else {
		// The call outlives the request: if the Cell goes away, the answer is
		// still recorded, and a repeat finds it.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.cfg.CallTimeout)
		defer cancel()
		var (
			res     CallResult
			callErr error
		)
		// The stored attempt, which activeRun matched to the caller's token,
		// not the attempt the request names.
		self := identity.Principal{Colony: r.Resource.Colony, Run: r.Resource.Name, Attempt: r.Status.GetAttempt()}
		if cred, err := b.credential(self, r, g.tool); err != nil {
			// Nothing was sent. The record says so, and the call is not retried.
			b.log.Error("tool broker: credential", "colony", m.GetColony(), "run", m.GetRun(), "tool", g.tool.GetMetadata().GetName(), "error", err)
			callErr = fmt.Errorf("%w: no credential", ErrNotSent)
		} else {
			res, callErr = b.servers.CallTool(cctx, Target{Endpoint: g.tool.GetSpec().GetEndpoint(), Credential: cred}, g.remote, args)
		}
		state, content, isError, outcome = b.settle(res, callErr)
	}
	raw, err := json.Marshal(content)
	if err == nil && len(raw) > b.cfg.MaxResultBytes {
		// The tool ran. Its answer is not kept, and the model is told so.
		content = errorContent("result_too_large", fmt.Sprintf("the tool's answer was larger than %d bytes and was dropped", b.cfg.MaxResultBytes))
		raw, err = json.Marshal(content)
		isError = true
	}
	if err != nil {
		content = errorContent("result_unusable", "the tool's answer could not be encoded")
		raw, _ = json.Marshal(content)
		isError = true
	}
	if ferr := b.calls.FinishToolCall(context.WithoutCancel(ctx), r.Resource.UID, m.GetStep(), m.GetCallId(), state, raw, isError); ferr != nil {
		// The call ran, but its record is still "started". A repeat reports an
		// unknown outcome, which is the safe reading.
		b.log.Error("tool broker: record result", "colony", m.GetColony(), "run", m.GetRun(), "call", m.GetCallId(), "error", ferr)
	}
	emit(outcome, isError, false)
	return respond(content, isError, false)
}

// settle turns what a tool server did into what to record.
func (b *Broker) settle(res CallResult, err error) (state store.ToolCallState, content map[string]any, isError bool, outcome string) {
	var rejected *RejectedError
	switch {
	case err == nil:
		return store.ToolCallCompleted, res.Content, res.IsError, outcomeCompleted
	case errors.Is(err, ErrNotSent):
		return store.ToolCallCompleted, errorContent("tool_unreachable", "the tool server could not be reached; the call was not sent"), true, outcomeFailed
	case errors.As(err, &rejected):
		return store.ToolCallCompleted, errorContent("tool_rejected", "the tool server answered with an error: "+truncateUTF8(rejected.Message, 512)), true, outcomeFailed
	default:
		b.log.Warn("tool broker: outcome unknown", "error", err)
		return store.ToolCallUnknown, unknownContent(), true, outcomeUnknown
	}
}

func errorContent(code, msg string) map[string]any {
	return map[string]any{"error": code, "message": msg}
}

func unknownContent() map[string]any {
	return errorContent("outcome_unknown",
		"the call was sent but no answer came back, so it may or may not have run; it will not be sent again. "+
			"Check the effect another way before deciding whether to call again.")
}

// replay answers a call that has been seen before. The caller holds the
// call's claim, so nothing else is running it.
func (b *Broker) replay(ctx context.Context, rec store.ToolCall, fp string, emit func(string, bool, bool)) (*connect.Response[v1alpha1.CallToolResponse], error) {
	if rec.Fingerprint != fp {
		return nil, invalid("this call_id was used for a different call at this step")
	}
	if rec.State == store.ToolCallStarted {
		// The Keeper stopped after sending, or before it saw an answer.
		err := b.calls.FinishToolCall(context.WithoutCancel(ctx), rec.RunUID, rec.Step, rec.CallID, store.ToolCallUnknown, mustJSON(unknownContent()), true)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			b.log.Error("tool broker: record unknown outcome", "run", rec.Run, "call", rec.CallID, "error", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
		}
		var gerr error
		if rec, gerr = b.calls.GetToolCall(ctx, rec.RunUID, rec.Step, rec.CallID); gerr != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
		}
	}
	switch rec.State {
	case store.ToolCallCompleted:
		var content map[string]any
		if err := json.Unmarshal(rec.Result, &content); err != nil {
			b.log.Error("tool broker: stored result is unreadable", "run", rec.Run, "call", rec.CallID, "error", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
		}
		emit(outcomeCompleted, rec.IsError, true)
		return respond(content, rec.IsError, true)
	case store.ToolCallUnknown:
		emit(outcomeUnknown, true, true)
		return respond(unknownContent(), true, true)
	}
	return nil, connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("broker: " + err.Error())
	}
	return b
}

func respond(content map[string]any, isError, replayed bool) (*connect.Response[v1alpha1.CallToolResponse], error) {
	s, err := structpb.NewStruct(content)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("broker: result is not representable: %w", err))
	}
	return connect.NewResponse(&v1alpha1.CallToolResponse{Content: s, IsError: isError, Replayed: replayed}), nil
}

// hold records a call that waits for an Approval, with the Approval, unless
// the call is already recorded. A new hold appends ApprovalRequested and
// moves the Run to WAITING_FOR_APPROVAL.
func (b *Broker) hold(ctx context.Context, p identity.Principal, g *granted, call store.ToolCall, args map[string]any, gate *policy.Gate) (store.ToolCall, store.Approval, bool, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return store.ToolCall{}, store.Approval{}, false, fmt.Errorf("encode arguments: %w", err)
	}
	now := b.cfg.Now()
	a := store.Approval{
		Colony: p.Colony, Name: store.NewApprovalName(now), Run: p.Run, Attempt: p.Attempt,
		Tool: call.Tool, RiskClass: policy.RiskOf(g.tool.GetSpec().GetRiskClass()), Policy: gate.Policy,
		Arguments: raw, Deadline: now.Add(gate.Timeout),
	}
	rec, created, err := b.calls.RequestApproval(ctx, call, a)
	if err != nil || !created {
		return rec, store.Approval{}, created, err
	}
	ref := events.Ref{Colony: p.Colony, Run: p.Run}
	e := events.ApprovalRequested(ref, p.Attempt, call.Step, call.CallID, a.Name, call.Tool, a.RiskClass, a.Policy, a.Deadline)
	if _, err := b.events.Append(context.WithoutCancel(ctx), e); err != nil {
		b.log.Warn("tool broker: append ApprovalRequested", "colony", p.Colony, "run", p.Run, "error", err)
	}
	if _, err := b.desk.Sync(ctx, p.Colony, p.Run, call.RunUID); err != nil {
		b.log.Warn("tool broker: settle run phase", "colony", p.Colony, "run", p.Run, "error", err)
	}
	b.log.Info("tool call held for approval", "colony", p.Colony, "run", p.Run, "approval", a.Name,
		"tool", call.Tool, "policy", a.Policy, "deadline", a.Deadline)
	return rec, a, true, nil
}

// awaitApproval answers a repeat of a held call: still pending, sent now that
// it is approved, or refused because it was denied or expired. The caller
// holds the call's claim.
func (b *Broker) awaitApproval(ctx context.Context, r *runs.Run, g *granted, gs []granted, m *v1alpha1.CallToolRequest,
	rec store.ToolCall, fp string, emit func(string, bool, bool)) (*connect.Response[v1alpha1.CallToolResponse], error) {
	if rec.Fingerprint != fp {
		return nil, invalid("this call_id was used for a different call at this step")
	}
	internal := func(msg string, err error) error {
		b.log.Error("tool broker: "+msg, "colony", rec.Colony, "run", rec.Run, "call", rec.CallID, "error", err)
		return connect.NewError(connect.CodeInternal, errors.New("broker: internal error"))
	}
	a, err := b.calls.ApprovalForCall(ctx, rec.RunUID, rec.Step, rec.CallID)
	if err != nil {
		return nil, internal("load approval", err)
	}
	if a, err = b.desk.ExpireIfDue(ctx, a); err != nil {
		return nil, internal("expire approval", err)
	}
	switch a.State {
	case store.ApprovalPending:
		// A new Cell, or a Keeper that restarted, finds the Run RUNNING.
		if _, err := b.desk.Sync(ctx, rec.Colony, rec.Run, rec.RunUID); err != nil {
			b.log.Warn("tool broker: settle run phase", "colony", rec.Colony, "run", rec.Run, "error", err)
		}
		return pendingResponse(a)
	case store.ApprovalApproved:
		if err := b.calls.StartApprovedCall(ctx, rec.RunUID, rec.Step, rec.CallID); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return nil, internal("start approved call", err)
			}
			// Already started or answered: answer from the record.
			cur, gerr := b.calls.GetToolCall(ctx, rec.RunUID, rec.Step, rec.CallID)
			if gerr != nil {
				return nil, internal("load call", gerr)
			}
			return b.replay(ctx, cur, fp, emit)
		}
		// What was approved is what is sent.
		var args map[string]any
		if err := json.Unmarshal(a.Arguments, &args); err != nil || args == nil {
			return nil, internal("decode approved arguments", err)
		}
		return b.execute(ctx, r, g, gs, m, args, emit)
	}
	code, why := "approval_denied", "the call was denied and not sent"
	if a.State == store.ApprovalExpired {
		code, why = "approval_expired", "the call was not decided in time and was not sent"
	}
	if a.Reason != "" {
		why += ": " + a.Reason
	}
	content := errorContent(code, why)
	err = b.calls.FinishToolCall(context.WithoutCancel(ctx), rec.RunUID, rec.Step, rec.CallID, store.ToolCallCompleted, mustJSON(content), true)
	if errors.Is(err, store.ErrNotFound) {
		cur, gerr := b.calls.GetToolCall(ctx, rec.RunUID, rec.Step, rec.CallID)
		if gerr != nil {
			return nil, internal("load call", gerr)
		}
		return b.replay(ctx, cur, fp, emit)
	}
	if err != nil {
		return nil, internal("record refusal", err)
	}
	emit(outcomeDenied, true, false)
	return respond(content, true, false)
}

// pendingResponse tells the Drone to ask again later. The content says
// done: false, as any wait does, so a Drone treats it like one.
func pendingResponse(a store.Approval) (*connect.Response[v1alpha1.CallToolResponse], error) {
	res, err := respond(map[string]any{
		"done": false, "status": "waiting_for_approval", "approval": a.Name,
		"deadline": a.Deadline.UTC().Format(time.RFC3339),
	}, false, false)
	if err != nil {
		return nil, err
	}
	res.Msg.Pending = true
	return res, nil
}
