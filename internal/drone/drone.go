package drone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

// Outcome says how a Drone ended when it did not fail.
type Outcome int

const (
	// Finished: the Run's outcome was reported with Finish.
	Finished Outcome = iota + 1
	// Cancelled: the Keeper asked the Drone to stop. It exits without Finish,
	// and the Keeper records the Run as cancelled.
	Cancelled
	// Replaced: another Cell has taken over the Run, or the Run is over. The
	// Drone exits without Finish.
	Replaced
)

// DefaultMaxSteps applies when an AgentVersion sets no limit, so that a model
// that never stops calling tools cannot run for ever.
const DefaultMaxSteps = 100

// Config is what a Drone needs. Keeper, Tokens, Broker, Model and Memory have
// no defaults.
type Config struct {
	Colony  string
	Run     string
	Attempt int32

	Keeper v1alpha1connect.DroneServiceClient
	Tokens *Tokens
	// Broker returns a client for the Tool Broker at the manifest's URL.
	Broker func(url string) v1alpha1connect.ToolBrokerServiceClient
	// Model returns the model for a manifest.
	Model func(m *v1alpha1.RunManifest) Model
	// Memory returns the memory for a manifest that has a memory section. A
	// manifest without one gets NoMemory, and Memory is not called.
	Memory func(m *v1alpha1.RunManifest) (Memory, error)

	// HeartbeatInterval defaults to 10 seconds.
	HeartbeatInterval time.Duration
	Backoff           Backoff
	// ModelRetries bounds the retries of a model call that failed in a way
	// that may not pass, such as a 500. A gateway that cannot be reached, or
	// one that says a call is in progress, is retried until the Run ends.
	ModelRetries int
	// FinishTimeout bounds how long Finish is retried. Defaults to 10 minutes.
	FinishTimeout time.Duration
	Log           *slog.Logger
	Now           func() time.Time
}

// Drone runs one attempt of one Run.
type Drone struct {
	cfg Config
	log *slog.Logger

	stop context.CancelCauseFunc

	hbMu  sync.Mutex // one Heartbeat at a time
	step  atomic.Int64
	ref   atomic.Value // string
	pause atomic.Bool
}

// New returns a Drone.
func New(cfg Config) *Drone {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 10 * time.Second
	}
	cfg.Backoff = cfg.Backoff.normalized()
	if cfg.ModelRetries <= 0 {
		cfg.ModelRetries = 5
	}
	if cfg.FinishTimeout <= 0 {
		cfg.FinishTimeout = 10 * time.Minute
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	d := &Drone{cfg: cfg, log: cfg.Log.With("colony", cfg.Colony, "run", cfg.Run, "attempt", cfg.Attempt)}
	d.ref.Store("")
	return d
}

// verdict is how the Run ended.
type verdict struct {
	phase   v1alpha1.RunPhase
	message string
	output  string
}

// failRun ends the Run as failed, with a message for the operator.
type failRun struct{ msg string }

func (e *failRun) Error() string { return e.msg }

// Run executes the attempt. It returns an error when the Drone cannot go on
// and has said nothing to the Keeper, which then replaces the Cell.
func (d *Drone) Run(parent context.Context) (Outcome, error) {
	boot, err := d.bootstrap(parent)
	if err != nil {
		return 0, err
	}
	d.cfg.Tokens.SetBearer(boot.GetIdentityToken())
	d.cfg.Tokens.SetMemory(boot.GetMemoryToken())

	ctx, stop := context.WithCancelCause(parent)
	d.stop = stop
	defer stop(nil)
	ctx, cancelTimeout := d.withTimeLimit(ctx, boot.GetManifest())
	defer cancelTimeout()

	beats := make(chan struct{})
	go func() {
		defer close(beats)
		d.heartbeats(ctx)
	}()
	// Report in at once, so that the Keeper sees the Run running and a signal
	// that is already waiting is not left for the first interval.
	if err := d.beat(ctx); err != nil {
		d.log.Warn("first heartbeat failed", "error", err)
	}
	v, err := d.loop(ctx, boot)
	stop(errEnded)
	<-beats

	return d.conclude(parent, ctx, v, err)
}

// errEnded stops the heartbeat once the loop is over.
var errEnded = errors.New("drone: the loop ended")

func (d *Drone) conclude(parent, ctx context.Context, v *verdict, err error) (Outcome, error) {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(err, errCancelled) || errors.Is(cause, errCancelled):
		d.log.Info("the Run was cancelled; exiting without Finish")
		return Cancelled, nil
	case errors.Is(err, errReplaced) || errors.Is(err, ErrReplaced) || errors.Is(cause, errReplaced):
		d.log.Info("this Cell has been replaced or the Run is over; exiting without Finish")
		return Replaced, nil
	case parent.Err() != nil:
		return 0, fmt.Errorf("drone: interrupted: %w", context.Cause(parent))
	}
	var fail *failRun
	switch {
	case errors.As(err, &fail):
		v = &verdict{phase: v1alpha1.RunPhase_RUN_PHASE_FAILED, message: fail.msg}
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded):
		v = &verdict{phase: v1alpha1.RunPhase_RUN_PHASE_FAILED, message: "the Run ran past its time limit"}
	case err != nil:
		return 0, err
	}
	switch outcome, ferr := d.finish(parent, v); {
	case ferr != nil:
		return 0, ferr
	default:
		return outcome, nil
	}
}

// withTimeLimit stops the loop when the AgentVersion's time limit has passed,
// counted from when the Run first started.
func (d *Drone) withTimeLimit(ctx context.Context, m *v1alpha1.RunManifest) (context.Context, context.CancelFunc) {
	limit := m.GetAgentVersion().GetSpec().GetLimits().GetTimeout().AsDuration()
	started := m.GetRun().GetStatus().GetStartedAt()
	if limit <= 0 || started == nil {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, started.AsTime().Add(limit))
}

func (d *Drone) bootstrap(ctx context.Context) (*v1alpha1.BootstrapResponse, error) {
	var out *v1alpha1.BootstrapResponse
	// Bootstrap succeeds once per attempt. If its reply is lost, asking again
	// is refused, and the Cell is replaced. Only a Keeper that cannot be
	// reached is worth asking again.
	for n := 0; ; n++ {
		res, err := d.cfg.Keeper.Bootstrap(ctx, connect.NewRequest(&v1alpha1.BootstrapRequest{
			Colony: d.cfg.Colony, Run: d.cfg.Run, Attempt: d.cfg.Attempt,
		}))
		if err == nil {
			out = res.Msg
			break
		}
		if connect.CodeOf(err) != connect.CodeUnavailable || n >= 8 {
			return nil, fmt.Errorf("drone: bootstrap: %w", err)
		}
		if err := sleep(ctx, d.cfg.Backoff.delay(n)); err != nil {
			return nil, fmt.Errorf("drone: bootstrap: %w", err)
		}
	}
	if out.GetManifest().GetAgentVersion().GetSpec() == nil || out.GetManifest().GetRun() == nil {
		return nil, errors.New("drone: bootstrap returned no manifest")
	}
	return out, nil
}

// heartbeats reports progress on an interval until ctx ends.
func (d *Drone) heartbeats(ctx context.Context) {
	t := time.NewTicker(d.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := d.beat(ctx); err != nil && !errors.Is(err, context.Canceled) {
				d.log.Warn("heartbeat failed", "error", err)
			}
		}
	}
}

// beat sends one Heartbeat and acts on the answer. A Cell that is told it is
// stale, or that the Run is cancelled, stops.
func (d *Drone) beat(ctx context.Context) error {
	d.hbMu.Lock()
	defer d.hbMu.Unlock()
	phase := v1alpha1.RunPhase_RUN_PHASE_RUNNING
	if d.pause.Load() {
		phase = v1alpha1.RunPhase_RUN_PHASE_PAUSED
	}
	ref, _ := d.ref.Load().(string)
	res, err := d.cfg.Keeper.Heartbeat(ctx, connect.NewRequest(&v1alpha1.HeartbeatRequest{
		Colony: d.cfg.Colony, Run: d.cfg.Run, Attempt: d.cfg.Attempt,
		Step: d.step.Load(), CheckpointRef: ref, Phase: phase,
	}))
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeFailedPrecondition, connect.CodePermissionDenied:
			d.stop(errReplaced)
		}
		return err
	}
	if v := res.Msg.GetIdentityToken(); v != "" {
		d.cfg.Tokens.SetBearer(v)
	}
	if v := res.Msg.GetMemoryToken(); v != "" {
		d.cfg.Tokens.SetMemory(v)
	}
	for _, s := range res.Msg.GetSignals() {
		switch s {
		case v1alpha1.ControlSignal_CONTROL_SIGNAL_CANCEL:
			d.stop(errCancelled)
		case v1alpha1.ControlSignal_CONTROL_SIGNAL_PAUSE:
			d.pause.Store(true)
		case v1alpha1.ControlSignal_CONTROL_SIGNAL_RESUME:
			d.pause.Store(false)
		}
	}
	return nil
}

// ended returns why the loop must stop, or nil.
func ended(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

// stopped asks the Keeper why a call was refused as stale, and returns the
// reason the loop must stop. A refusal that is not about this attempt returns
// nil.
func (d *Drone) stopped(ctx context.Context) error {
	if err := ended(ctx); err != nil {
		return err
	}
	_ = d.beat(ctx)
	return ended(ctx)
}

func (d *Drone) waitWhilePaused(ctx context.Context) error {
	for d.pause.Load() {
		if err := sleep(ctx, d.cfg.Backoff.Min); err != nil {
			return err
		}
	}
	return ended(ctx)
}

// finish reports the Run's outcome, asking again while the Keeper is away.
func (d *Drone) finish(parent context.Context, v *verdict) (Outcome, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), d.cfg.FinishTimeout)
	defer cancel()
	var result *structpb.Struct
	if v.phase == v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED {
		var err error
		if result, err = structpb.NewStruct(map[string]any{"output": v.output}); err != nil {
			return 0, fmt.Errorf("drone: encode result: %w", err)
		}
	}
	ref, _ := d.ref.Load().(string)
	for n := 0; ; n++ {
		_, err := d.cfg.Keeper.Finish(ctx, connect.NewRequest(&v1alpha1.FinishRequest{
			Colony: d.cfg.Colony, Run: d.cfg.Run, Attempt: d.cfg.Attempt,
			Phase: v.phase, Result: result, Message: v.message, Step: d.step.Load(), CheckpointRef: ref,
		}))
		switch {
		case err == nil:
			d.log.Info("the Run finished", "phase", v.phase.String(), "steps", d.step.Load())
			return Finished, nil
		case connect.CodeOf(err) == connect.CodeFailedPrecondition:
			// Another Cell has the Run, or it is already over.
			return Replaced, nil
		case !transient(err):
			return 0, fmt.Errorf("drone: finish: %w", err)
		}
		if err := sleep(ctx, d.cfg.Backoff.delay(n)); err != nil {
			return 0, fmt.Errorf("drone: finish: %w", err)
		}
	}
}

// ------------------------------------------------------------------ the loop

func (d *Drone) loop(ctx context.Context, boot *v1alpha1.BootstrapResponse) (*verdict, error) {
	m := boot.GetManifest()
	spec := m.GetAgentVersion().GetSpec()
	mem, err := d.memory(m)
	if err != nil {
		return nil, err
	}
	model := d.cfg.Model(m)
	tools, err := d.listTools(ctx, m)
	if err != nil {
		return nil, err
	}
	byName := map[string]ToolSpec{}
	for _, t := range tools {
		byName[t.Name] = t
	}

	cp, err := mem.Load(ctx)
	if err != nil {
		return nil, d.classify(ctx, err)
	}
	prefix := m.GetMemory().GetKeyPrefix()
	if cp == nil {
		cp = &Checkpoint{Messages: initialMessages(spec, m.GetRun())}
		for i, msg := range cp.Messages {
			if err := mem.Append(ctx, d.event(prefix+fmt.Sprintf("init/%d", i), msg)); err != nil {
				return nil, d.classify(ctx, err)
			}
		}
	} else {
		d.log.Info("resuming from a checkpoint", "steps", cp.steps())
	}
	d.step.Store(cp.steps())

	maxSteps := spec.GetLimits().GetMaxSteps()
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}
	save := func() error {
		ref, err := mem.Save(ctx, *cp)
		if err != nil {
			return d.classify(ctx, err)
		}
		d.ref.Store(ref)
		return nil
	}

	for {
		if err := d.waitWhilePaused(ctx); err != nil {
			return nil, err
		}

		// Tool calls of a reply that was saved but not yet answered: the Cell
		// that saved it stopped before, or while, running them. The Broker
		// returns what it recorded for a call that already ran.
		if calls, step := cp.pending(); len(calls) > 0 {
			if err := mem.Append(ctx, d.event(prefix+fmt.Sprintf("step/%d/reply", step), lastAssistant(cp))); err != nil {
				return nil, d.classify(ctx, err)
			}
			for i, tc := range calls {
				content, err := d.runTool(ctx, m, step, tc, byName)
				if err != nil {
					return nil, err
				}
				msg := Message{Role: "tool", ToolCallID: tc.ID, Content: content}
				cp.Messages = append(cp.Messages, msg)
				if err := mem.Append(ctx, d.event(prefix+fmt.Sprintf("step/%d/tool/%d", step, i), msg)); err != nil {
					return nil, d.classify(ctx, err)
				}
			}
			if err := save(); err != nil {
				return nil, err
			}
			d.step.Store(cp.steps())
			if err := d.beat(ctx); err != nil && ended(ctx) != nil {
				return nil, ended(ctx)
			}
			continue
		}

		// A final reply that was saved before the Cell could log or report it.
		if last := cp.Messages[len(cp.Messages)-1]; last.Role == "assistant" {
			return d.conclusion(ctx, mem, prefix, cp)
		}

		if cp.steps() >= maxSteps {
			return nil, &failRun{msg: fmt.Sprintf("the Run reached its limit of %d steps", maxSteps)}
		}
		reply, err := d.complete(ctx, model, cp.Messages, tools)
		if err != nil {
			return nil, err
		}
		step := cp.steps()
		cp.Messages = append(cp.Messages, assistantMessage(reply, step))
		// The reply is saved before any tool runs. If it were not, a Cell that
		// stopped during a tool would ask the model again, get other call ids,
		// and the Broker could not tell that the tool had run.
		if err := save(); err != nil {
			return nil, err
		}
		d.step.Store(cp.steps())
		if len(reply.ToolCalls) == 0 {
			return d.conclusion(ctx, mem, prefix, cp)
		}
	}
}

// memory returns the Run's memory. A manifest without memory means the Keeper
// has no mindD: the Run still runs, with nothing to resume from.
func (d *Drone) memory(m *v1alpha1.RunManifest) (Memory, error) {
	if m.GetMemory() == nil {
		d.log.Info("the manifest has no memory: no checkpoint is kept, and a lost Cell starts the Run again")
		return NoMemory{}, nil
	}
	return d.cfg.Memory(m)
}

// conclusion logs the final reply and returns it as the Run's output. Logging
// is idempotent, so a Cell that resumes after the reply was saved logs it too
// if the first one did not get to.
func (d *Drone) conclusion(ctx context.Context, mem Memory, prefix string, cp *Checkpoint) (*verdict, error) {
	last := lastAssistant(cp)
	if err := mem.Append(ctx, d.event(prefix+fmt.Sprintf("step/%d/reply", cp.steps()-1), last)); err != nil {
		return nil, d.classify(ctx, err)
	}
	return &verdict{phase: v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED, output: last.Content}, nil
}

// classify turns a memory error into the reason to stop, when it is one.
func (d *Drone) classify(ctx context.Context, err error) error {
	if errors.Is(err, ErrReplaced) {
		d.stop(errReplaced)
		return errReplaced
	}
	if e := ended(ctx); e != nil {
		return e
	}
	return err
}

func lastAssistant(cp *Checkpoint) Message {
	for i := len(cp.Messages) - 1; i >= 0; i-- {
		if cp.Messages[i].Role == "assistant" {
			return cp.Messages[i]
		}
	}
	return Message{}
}

func (d *Drone) event(key string, m Message) Event {
	return Event{DedupKey: key, Role: m.Role, Payload: mustJSON(m)}
}

// initialMessages is the start of every transcript: the instructions, then
// the Run's input.
func initialMessages(spec *v1alpha1.AgentVersionSpec, run *v1alpha1.Run) []Message {
	var out []Message
	if s := spec.GetInstructions(); s != "" {
		out = append(out, Message{Role: "system", Content: s})
	}
	out = append(out, Message{Role: "user", Content: inputText(run.GetSpec().GetInput())})
	return out
}

// inputText is the Run's input as the first user message: the text of a
// "prompt" field if the input has one, and otherwise the input as JSON.
func inputText(in *structpb.Struct) string {
	if in == nil || len(in.GetFields()) == 0 {
		return "Begin."
	}
	if p, ok := in.GetFields()["prompt"]; ok && len(in.GetFields()) == 1 {
		if s := p.GetStringValue(); s != "" {
			return s
		}
	}
	b, err := json.Marshal(in.AsMap())
	if err != nil {
		return "Begin."
	}
	return string(b)
}

// assistantMessage turns a reply into a transcript entry. Every tool call gets
// an id that is unique within the reply and short enough for the Broker, since
// the id is what makes a repeat of the call recognisable. The ids are kept in
// the checkpoint, so a resumed Cell uses the same ones.
func assistantMessage(r Reply, step int64) Message {
	m := Message{Role: "assistant", Content: r.Content}
	seen := map[string]bool{}
	for i, tc := range r.ToolCalls {
		if tc.ID == "" || len(tc.ID) > maxModelCallIDLen || seen[tc.ID] {
			tc.ID = fmt.Sprintf("call_%d_%d", step, i)
		}
		seen[tc.ID] = true
		tc.Type = "function"
		m.ToolCalls = append(m.ToolCalls, tc)
	}
	return m
}

// maxModelCallIDLen leaves room under the Broker's limit for the suffix a
// repeated wait adds.
const maxModelCallIDLen = 100
