package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

const (
	// DefaultRunTokenTTL is how long a Drone's identity token lasts. Heartbeat
	// replaces it once less than half of that is left.
	DefaultRunTokenTTL = time.Hour

	maxDroneRequestBytes = 1 << 20
	maxCheckpointRefLen  = 1024
	maxFinishMessageLen  = 4096

	finishedByDrone = "DroneReported"
)

// RunTokenIssuer signs a Run's identity token. identity.Issuer implements it.
type RunTokenIssuer interface {
	Run(identity.RunGrant) (string, error)
}

// MemoryTokenIssuer signs a Run's mindD capability token.
// identity.MemoryIssuer implements it.
type MemoryTokenIssuer interface {
	Issue(identity.MemoryGrant) (string, error)
}

type droneMemory struct {
	issuer MemoryTokenIssuer
	layout memory.Layout
}

// DroneHandler implements DroneService. The interceptor has already confined
// the caller's token to the Run and attempt the request names (authz.go).
// This handler checks the other half: that the attempt is still the Run's
// current one, so a Cell that was replaced cannot change anything.
type DroneHandler struct {
	store    store.ResourceStore
	issuer   RunTokenIssuer
	tokenTTL time.Duration
	now      func() time.Time
	// memory is nil when the Keeper has no mindD configured.
	memory *droneMemory
	// modelGatewayURL is empty when the Keeper serves no Model Gateway.
	modelGatewayURL string
	// toolBrokerURL is empty when the Keeper serves no Tool Broker.
	toolBrokerURL string
}

// NewDroneHandler returns a DroneHandler. now may be nil.
func NewDroneHandler(s store.ResourceStore, issuer RunTokenIssuer, now func() time.Time) *DroneHandler {
	if now == nil {
		now = time.Now
	}
	return &DroneHandler{store: s, issuer: issuer, tokenTTL: DefaultRunTokenTTL, now: now}
}

// WithMemory makes Bootstrap tell each Drone where its Run's memory is, with a
// capability token for it. The token is refreshed along with the Run token and
// lasts as long. mindD cannot see that an attempt was replaced, so a replaced
// Cell that survived would keep its access until the token expired.
func (h *DroneHandler) WithMemory(issuer MemoryTokenIssuer, layout memory.Layout) *DroneHandler {
	h.memory = &droneMemory{issuer: issuer, layout: layout}
	return h
}

// WithModelGateway makes Bootstrap tell each Drone where its Model Gateway
// is. The gateway then counts tokens, so the counts a Drone reports are
// ignored.
func (h *DroneHandler) WithModelGateway(url string) *DroneHandler {
	h.modelGatewayURL = url
	return h
}

// WithToolBroker makes Bootstrap tell each Drone where its Tool Broker is.
// The manifest lists no tools: a Drone asks for them with ListRunTools, which
// it can repeat, while Bootstrap succeeds only once per attempt and must not
// depend on a tool server being up.
func (h *DroneHandler) WithToolBroker(url string) *DroneHandler {
	h.toolBrokerURL = url
	return h
}

// record applies a Drone's progress report.
func (h *DroneHandler) record(s *v1alpha1.RunStatus, p progress) {
	tokens := s.Tokens
	record(s, p)
	if h.modelGatewayURL != "" {
		s.Tokens = tokens
	}
}

// memoryToken returns "" when no memory is configured.
func (h *DroneHandler) memoryToken(r *runs.Run) (string, error) {
	if h.memory == nil {
		return "", nil
	}
	return h.memory.issuer.Issue(h.memory.layout.Grant(r.Resource.Colony, r.Spec.GetAgentRef(), r.Resource.UID, h.tokenTTL))
}

func failedPrecondition(msg string) error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New(msg))
}

var errStaleAttempt = failedPrecondition("api: this attempt is no longer the Run's current one")

// requireRunningAttempt checks that attempt is current, has bootstrapped and
// has not been closed.
func requireRunningAttempt(r *runs.Run, attempt int32) error {
	switch {
	case r.Status.Attempt != attempt:
		return errStaleAttempt
	case r.Status.BootstrappedAttempt != attempt:
		return failedPrecondition("api: this attempt has not bootstrapped")
	case !runs.Active(r.Status.Phase):
		return failedPrecondition(fmt.Sprintf("api: the Run is not running (%s)", r.Status.Phase))
	}
	return nil
}

func droneErr(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	return mapStoreErr(err)
}

func (h *DroneHandler) runToken(r *runs.Run, agentVersion *v1alpha1.AgentVersion, attempt int32) (string, error) {
	return h.issuer.Run(identity.RunGrant{
		Colony: r.Resource.Colony, Run: r.Resource.Name, Attempt: attempt,
		Agent: r.Spec.GetAgentRef(), AgentVersion: agentVersion.GetMetadata().GetName(),
		Session: r.Spec.GetSessionRef(), ParentRun: r.Spec.GetParentRunRef(),
		OnBehalfOf: r.OnBehalfOf(), TTL: h.tokenTTL,
	})
}

func (h *DroneHandler) agentVersion(ctx context.Context, r *runs.Run) (*v1alpha1.AgentVersion, error) {
	res, err := h.store.Get(ctx, "AgentVersion", r.Resource.Colony, r.Status.AgentVersionRef)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	av, err := resourceToAgentVersion(res)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	// The Drone enforces max_steps and the timeout from the manifest, so it
	// gets the limits the Run's Policies leave it (ADR-0009).
	av.Spec = policy.WithLimits(r.Status.GetPolicy(), av.GetSpec())
	return av, nil
}

// checkBootstrap says whether attempt may bootstrap the Run now.
func checkBootstrap(r *runs.Run, attempt int32) error {
	switch {
	case r.Status.Attempt != attempt:
		return errStaleAttempt
	case r.Status.BootstrappedAttempt >= attempt:
		return failedPrecondition("api: this attempt has already bootstrapped")
	case r.Status.Phase != v1alpha1.RunPhase_RUN_PHASE_SCHEDULING:
		return failedPrecondition(fmt.Sprintf("api: the Run is not waiting for a Drone (%s)", r.Status.Phase))
	case r.Spec.GetCancel():
		return failedPrecondition("api: the Run is cancelled")
	}
	return nil
}

// Bootstrap hands a new Cell its manifest and working token, at most once per
// attempt. If the reply is lost the Drone cannot ask again: the attempt is
// replaced after the heartbeat timeout.
func (h *DroneHandler) Bootstrap(ctx context.Context, req *connect.Request[v1alpha1.BootstrapRequest]) (*connect.Response[v1alpha1.BootstrapResponse], error) {
	m := req.Msg
	attempt := m.GetAttempt()

	// Everything that can fail is done before the attempt is claimed.
	r, err := runs.Get(ctx, h.store, m.GetColony(), m.GetRun())
	if err != nil {
		return nil, mapStoreErr(err)
	}
	if err := checkBootstrap(r, attempt); err != nil {
		return nil, err
	}
	av, err := h.agentVersion(ctx, r)
	if err != nil {
		return nil, err
	}
	token, err := h.runToken(r, av, attempt)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	memoryToken, err := h.memoryToken(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var mindCA string
	if h.memory != nil && h.memory.layout.CA != nil {
		if mindCA, err = h.memory.layout.CA(); err != nil {
			slog.Error("drone bootstrap: read mindD's CA", "colony", r.Resource.Colony, "run", r.Resource.Name, "error", err)
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("drone: mindD's CA is not available; try again"))
		}
	}

	r, err = runs.Update(ctx, h.store, m.GetColony(), m.GetRun(), func(r *runs.Run) error {
		if err := checkBootstrap(r, attempt); err != nil {
			return err
		}
		now := timestamppb.New(h.now())
		r.Status.Phase = v1alpha1.RunPhase_RUN_PHASE_RUNNING
		r.Status.BootstrappedAttempt = attempt
		r.Status.LastHeartbeatAt = now
		if r.Status.StartedAt == nil {
			r.Status.StartedAt = now
		}
		r.Status.Message = ""
		return nil
	})
	if err != nil {
		return nil, droneErr(err)
	}

	manifest := &v1alpha1.RunManifest{
		Run:             &v1alpha1.Run{Metadata: toObjectMeta(r.Resource), Spec: r.Spec, Status: r.Status},
		AgentVersion:    av,
		ModelGatewayUrl: h.modelGatewayURL,
		ToolBrokerUrl:   h.toolBrokerURL,
	}
	if h.memory != nil {
		manifest.Memory = h.memory.layout.Config(r.Resource.UID)
		manifest.Memory.CaPem = mindCA
	}
	return connect.NewResponse(&v1alpha1.BootstrapResponse{
		Manifest:      manifest,
		MemoryToken:   memoryToken,
		IdentityToken: token,
		Resume:        attempt > 1,
		CheckpointRef: r.Status.Checkpoint,
	}), nil
}

// progress is what Heartbeat and Finish report.
type progress interface {
	GetStep() int64
	GetTokens() *v1alpha1.TokenUsage
	GetCheckpointRef() string
}

func validateProgress(p progress) error {
	t := p.GetTokens()
	switch {
	case p.GetStep() < 0 || t.GetInput() < 0 || t.GetOutput() < 0 || t.GetTotal() < 0:
		return invalidArgument("api: step and token counts must not be negative")
	case len(p.GetCheckpointRef()) > maxCheckpointRefLen:
		return invalidArgument(fmt.Sprintf("api: checkpoint_ref is longer than %d bytes", maxCheckpointRefLen))
	}
	return nil
}

// record keeps counters from going backwards, which a late report would do.
func record(s *v1alpha1.RunStatus, p progress) {
	s.Steps = max(s.Steps, p.GetStep())
	if t := p.GetTokens(); t != nil && t.GetTotal() >= s.GetTokens().GetTotal() {
		s.Tokens = proto.Clone(t).(*v1alpha1.TokenUsage)
	}
	if c := p.GetCheckpointRef(); c != "" {
		s.Checkpoint = c
	}
}

// Heartbeat records progress and returns pending control signals. The
// request's phase is ignored: the Keeper's view wins.
func (h *DroneHandler) Heartbeat(ctx context.Context, req *connect.Request[v1alpha1.HeartbeatRequest]) (*connect.Response[v1alpha1.HeartbeatResponse], error) {
	m := req.Msg
	if err := validateProgress(m); err != nil {
		return nil, err
	}
	r, err := runs.Update(ctx, h.store, m.GetColony(), m.GetRun(), func(r *runs.Run) error {
		if err := requireRunningAttempt(r, m.GetAttempt()); err != nil {
			return err
		}
		h.record(r.Status, m)
		r.Status.LastHeartbeatAt = timestamppb.New(h.now())
		return nil
	})
	if err != nil {
		return nil, droneErr(err)
	}

	out := &v1alpha1.HeartbeatResponse{ServerTime: timestamppb.New(h.now())}
	if r.Spec.GetCancel() {
		out.Signals = []v1alpha1.ControlSignal{v1alpha1.ControlSignal_CONTROL_SIGNAL_CANCEL}
	}
	p, _ := identity.PrincipalFromContext(ctx)
	if !p.ExpiresAt.IsZero() && p.ExpiresAt.Sub(h.now()) < h.tokenTTL/2 {
		av, err := h.agentVersion(ctx, r)
		if err != nil {
			return nil, err
		}
		if out.IdentityToken, err = h.runToken(r, av, m.GetAttempt()); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if out.MemoryToken, err = h.memoryToken(r); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(out), nil
}

var errAlreadyFinished = errors.New("api: already finished")

// finishedBy reports whether m is a repeat of the Finish that closed the Run.
func finishedBy(r *runs.Run, m *v1alpha1.FinishRequest) bool {
	return runs.Condition(r.Status, runs.ConditionFinished).GetReason() == finishedByDrone &&
		r.Status.Attempt == m.GetAttempt() && r.Status.Phase == m.GetPhase() &&
		r.Status.Message == m.GetMessage() && proto.Equal(r.Status.Result, m.GetResult())
}

// Finish records the outcome of a Run. Repeating an accepted Finish succeeds,
// so a Drone that lost the reply can send it again.
func (h *DroneHandler) Finish(ctx context.Context, req *connect.Request[v1alpha1.FinishRequest]) (*connect.Response[v1alpha1.FinishResponse], error) {
	m := req.Msg
	if err := validateProgress(m); err != nil {
		return nil, err
	}
	switch m.GetPhase() {
	case v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED, v1alpha1.RunPhase_RUN_PHASE_FAILED:
	default:
		return nil, invalidArgument("api: phase must be RUN_PHASE_SUCCEEDED or RUN_PHASE_FAILED")
	}
	if len(m.GetMessage()) > maxFinishMessageLen {
		return nil, invalidArgument(fmt.Sprintf("api: message is longer than %d bytes", maxFinishMessageLen))
	}

	_, err := runs.Update(ctx, h.store, m.GetColony(), m.GetRun(), func(r *runs.Run) error {
		if finishedBy(r, m) {
			return errAlreadyFinished
		}
		if err := requireRunningAttempt(r, m.GetAttempt()); err != nil {
			return err
		}
		h.record(r.Status, m)
		now := h.now()
		r.Status.Phase = m.GetPhase()
		r.Status.Result = m.GetResult()
		r.Status.Message = m.GetMessage()
		r.Status.FinishedAt = timestamppb.New(now)
		runs.SetCondition(r.Status, runs.ConditionFinished, finishedByDrone, now)
		return nil
	})
	if err != nil && !errors.Is(err, errAlreadyFinished) {
		return nil, droneErr(err)
	}
	return connect.NewResponse(&v1alpha1.FinishResponse{}), nil
}
