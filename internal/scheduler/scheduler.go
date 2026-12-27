// Package scheduler drives Runs: it creates the Cell for each attempt through
// an Executor, notices Cells that are lost, and enforces cancellation and time
// limits. It never executes agent logic.
//
// It is a poller over the Run resources and keeps no state a restart would
// need: the store says what each Run should be doing and the Executor says
// which Cells exist.
//
// Two rules keep it safe next to the Drone service, which writes the same
// status:
//
//   - A decision is saved only if the Run is unchanged since it was read, and
//     a Run is always read before the Cell it is judged by. When a Cell
//     finishes and is found gone at the same moment, one write wins.
//   - The next attempt is recorded first, which locks the old Cell out of the
//     API, and its Cell is created only once the Executor has confirmed that
//     no Cell of another attempt is still running.
//
// The Cells of earlier attempts are stopped but kept until the Run is
// terminal, and for CellRetention after that, so that their logs can still
// be read (RunService.Logs). Then they are removed.
//
// One Keeper per hive is assumed. Events are written after the status change
// they describe, so a crash in between loses the Event; the status is what
// counts.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/approval"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// Environment variables the Scheduler sets in every Cell. An AgentVersion may
// not set variables starting with envPrefix.
const (
	EnvKeeperURL      = "HIVED_KEEPER_URL"
	EnvBootstrapToken = "HIVED_BOOTSTRAP_TOKEN" //nolint:gosec // a variable name, not a credential
	EnvColony         = "HIVED_COLONY"
	EnvRun            = "HIVED_RUN"
	EnvAttempt        = "HIVED_ATTEMPT"

	envPrefix     = "HIVED_"
	maxMessageLen = 1024
)

// Config tunes a Scheduler. Zero values take the defaults in New.
type Config struct {
	// KeeperURL is how a Cell reaches this Keeper.
	KeeperURL string
	// DefaultImage runs Agents whose AgentVersion names no image.
	DefaultImage string
	// ModelProviders are the model providers the Keeper serves. Nil means it
	// serves no Model Gateway, so nothing is checked.
	ModelProviders []string

	// Interval is the time between passes.
	Interval time.Duration
	// BootstrapTimeout is how long an attempt has from its start until its
	// Drone bootstraps, including retries of a failing Provision.
	BootstrapTimeout time.Duration
	// HeartbeatTimeout is how long a running Drone may be silent.
	HeartbeatTimeout time.Duration
	// CancelGrace is how long a running Drone has to exit once cancelled.
	CancelGrace time.Duration
	// ExitGrace is how long the Cell of a finished Run has to exit by itself.
	ExitGrace time.Duration
	// CellRetention is how long the stopped Cells of a terminal Run are kept,
	// counted from when it ended, so that their logs stay readable. Zero
	// removes them as soon as they have stopped. Unlike the other fields,
	// zero is not replaced by a default.
	CellRetention time.Duration
	// ProvisionRetry is the pause after a failed Provision.
	ProvisionRetry time.Duration
	// CallTimeout bounds each Executor call.
	CallTimeout time.Duration
	// MaxAttempts bounds the Cells a Run may use.
	MaxAttempts int32
	// Concurrency bounds the Runs handled at once.
	Concurrency int
	// Now is the clock.
	Now func() time.Time
	// Approvals, when set, lets the Scheduler expire the Approvals of a Run
	// past their deadline or when the Run ends (ADR-0009).
	Approvals store.ApprovalStore
}

// BootstrapIssuer signs the token a new Cell starts with. identity.Issuer
// implements it.
type BootstrapIssuer interface {
	Bootstrap(identity.RunGrant) (string, error)
}

// Scheduler drives Runs. Tick and Run must not be called concurrently.
type Scheduler struct {
	cfg       Config
	resources store.ResourceStore
	events    store.EventStore
	exec      executor.Executor
	issuer    BootstrapIssuer
	desk      *approval.Desk // nil without Config.Approvals
	log       *slog.Logger

	// startedAt floors the timeouts that depend on a Drone reaching the
	// Keeper, so that time the Keeper was down does not count against it.
	startedAt    time.Time
	executorName string

	mu      sync.Mutex
	retryAt map[string]time.Time // Run UID -> earliest next Provision
}

// New returns a Scheduler.
func New(ctx context.Context, cfg Config, resources store.ResourceStore, es store.EventStore,
	exec executor.Executor, issuer BootstrapIssuer, log *slog.Logger,
) (*Scheduler, error) {
	if cfg.KeeperURL == "" {
		return nil, errors.New("scheduler: the Keeper URL for Cells is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.Interval, time.Second)
	def(&cfg.BootstrapTimeout, 2*time.Minute)
	def(&cfg.HeartbeatTimeout, time.Minute)
	def(&cfg.CancelGrace, 30*time.Second)
	def(&cfg.ExitGrace, 10*time.Second)
	def(&cfg.ProvisionRetry, 5*time.Second)
	def(&cfg.CallTimeout, 30*time.Second)
	if cfg.CellRetention < 0 {
		return nil, errors.New("scheduler: cell retention must not be negative")
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 8
	}
	// The bootstrap token has to outlive the window it is meant for.
	if cfg.BootstrapTimeout >= identity.MaxBootstrapTTL {
		return nil, fmt.Errorf("scheduler: bootstrap timeout must be under %s", identity.MaxBootstrapTTL)
	}
	caps, err := exec.Capabilities(ctx)
	if err != nil {
		return nil, fmt.Errorf("scheduler: executor capabilities: %w", err)
	}
	s := &Scheduler{
		cfg: cfg, resources: resources, events: es, exec: exec, issuer: issuer, log: log,
		startedAt: cfg.Now(), executorName: caps.Name, retryAt: map[string]time.Time{},
	}
	if cfg.Approvals != nil {
		s.desk = approval.New(resources, cfg.Approvals, es, cfg.Now, log)
	}
	return s, nil
}

// Run makes a pass every Interval until ctx is done. Cells keep running when
// it returns, and the next Scheduler picks them up.
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.Interval)
	defer ticker.Stop()
	for {
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("scheduler pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick makes one pass: it advances every unfinished Run and then removes the
// Cells nothing needs. A Run that fails to advance is logged and retried on
// the next pass.
func (s *Scheduler) Tick(ctx context.Context) error {
	active, err := s.activeRuns(ctx)
	if err != nil {
		return fmt.Errorf("scheduler: list runs: %w", err)
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, s.cfg.Concurrency)
	for _, r := range active {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			defer func() {
				if p := recover(); p != nil {
					s.log.Error("panic while scheduling", "colony", r.Resource.Colony, "run", r.Resource.Name, "panic", p)
				}
			}()
			err := s.reconcile(ctx, r)
			switch {
			case err == nil || ctx.Err() != nil:
			case errors.Is(err, store.ErrConflict):
				// Someone else changed the Run. Decide again next pass.
				s.log.Debug("run changed while scheduling", "colony", r.Resource.Colony, "run", r.Resource.Name)
			default:
				s.log.Error("scheduling failed", "colony", r.Resource.Colony, "run", r.Resource.Name, "error", err)
			}
		})
	}
	wg.Wait()
	// The sweep never overlaps a Provision: both happen only in Tick.
	return s.sweep(ctx)
}

// activeRuns lists every unfinished Run. It reads all Runs on each pass,
// which is fine at M1 scale.
func (s *Scheduler) activeRuns(ctx context.Context) ([]*runs.Run, error) {
	var out []*runs.Run
	opts := store.ListOptions{PageSize: store.MaxPageSize}
	for {
		page, err := s.resources.List(ctx, runs.Kind, opts)
		if err != nil {
			return nil, err
		}
		for _, res := range page.Items {
			r, err := runs.Decode(res)
			if err != nil {
				s.log.Error("skipping unreadable run", "error", err)
				continue
			}
			if !runs.Terminal(r.Status.Phase) {
				out = append(out, r)
			}
		}
		if page.NextPageToken == "" {
			return out, nil
		}
		opts.PageToken = page.NextPageToken
	}
}

func (s *Scheduler) reconcile(ctx context.Context, r *runs.Run) error {
	phase := r.Status.Phase
	pending := phase == v1alpha1.RunPhase_RUN_PHASE_PENDING || phase == v1alpha1.RunPhase_RUN_PHASE_UNSPECIFIED

	// No Drone is working yet, so there is nothing to wait for.
	if r.Spec.GetCancel() && (pending || phase == v1alpha1.RunPhase_RUN_PHASE_SCHEDULING) {
		return s.cancel(ctx, r, "cancelled before the Drone started")
	}
	if pending {
		return s.schedule(ctx, r)
	}
	if timedOut, err := s.checkTimeout(ctx, r); timedOut || err != nil {
		return err
	}
	switch phase {
	case v1alpha1.RunPhase_RUN_PHASE_SCHEDULING:
		return s.reconcileScheduling(ctx, r)
	case v1alpha1.RunPhase_RUN_PHASE_RUNNING:
		return s.reconcileRunning(ctx, r)
	case v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL:
		// Expiring an Approval changes the Run, so the rest waits for the
		// next pass.
		if expired, err := s.expireApprovals(ctx, r, false); expired > 0 || err != nil {
			return err
		}
		// Normally the decision itself moves the Run back to RUNNING. This
		// catches a decision whose phase change was lost.
		if s.desk != nil {
			if changed, err := s.desk.Sync(ctx, r.Resource.Colony, r.Resource.Name, r.Resource.UID); changed || err != nil {
				return err
			}
		}
		return s.reconcileRunning(ctx, r)
	default:
		return fmt.Errorf("scheduler: cannot handle phase %s", phase)
	}
}

// since returns when a condition was set, but no earlier than this Scheduler
// started.
func (s *Scheduler) since(t time.Time) time.Time {
	if t.Before(s.startedAt) {
		return s.startedAt
	}
	return t
}

func ref(r *runs.Run) events.Ref {
	return events.Ref{Colony: r.Resource.Colony, Run: r.Resource.Name}
}

func (s *Scheduler) emit(ctx context.Context, e store.Event) {
	if _, err := s.events.Append(ctx, e); err != nil {
		s.log.Error("event lost", "colony", e.Colony, "run", e.Run, "type", e.Type, "error", err)
	}
}

// end moves a Run to a terminal phase.
func (s *Scheduler) end(ctx context.Context, r *runs.Run, phase v1alpha1.RunPhase, message string) error {
	r.Status.Phase = phase
	r.Status.Message = truncate(message)
	r.Status.FinishedAt = timestamppb.New(s.cfg.Now())
	if err := runs.Save(ctx, s.resources, r); err != nil {
		return err
	}
	s.forget(r)
	s.log.Info("run ended", "colony", r.Resource.Colony, "run", r.Resource.Name, "phase", phase.String(), "message", message)
	if _, err := s.expireApprovals(ctx, r, true); err != nil {
		// Deciding one later finds the Run over and expires it then.
		s.log.Warn("expire approvals of an ended run", "colony", r.Resource.Colony, "run", r.Resource.Name, "error", err)
	}
	return nil
}

// expireApprovals expires the Run's pending Approvals that are past their
// deadline, or all of them when the Run has ended, and says how many.
func (s *Scheduler) expireApprovals(ctx context.Context, r *runs.Run, ended bool) (int, error) {
	if s.desk == nil {
		return 0, nil
	}
	return s.desk.Expire(ctx, r.Resource.UID, ended)
}

func (s *Scheduler) fail(ctx context.Context, r *runs.Run, message string) error {
	return s.end(ctx, r, v1alpha1.RunPhase_RUN_PHASE_FAILED, message)
}

func (s *Scheduler) cancel(ctx context.Context, r *runs.Run, message string) error {
	if err := s.end(ctx, r, v1alpha1.RunPhase_RUN_PHASE_CANCELLED, message); err != nil {
		return err
	}
	s.emit(ctx, events.RunCancelled(ref(r), r.Status.Attempt, r.Status.Steps))
	return nil
}

// checkTimeout enforces AgentVersion.spec.limits.timeout. It is wall clock
// time since the first Drone started, across attempts and Keeper restarts.
func (s *Scheduler) checkTimeout(ctx context.Context, r *runs.Run) (bool, error) {
	if r.Status.StartedAt == nil {
		return false, nil
	}
	av, err := s.agentVersion(ctx, r.Resource.Colony, r.Status.AgentVersionRef)
	if err != nil {
		return false, err
	}
	limit := policy.Limits(r.Status.GetPolicy(), av.GetLimits()).GetTimeout()
	if limit == nil || limit.AsDuration() <= 0 || s.cfg.Now().Sub(r.Status.StartedAt.AsTime()) < limit.AsDuration() {
		return false, nil
	}
	if err := s.end(ctx, r, v1alpha1.RunPhase_RUN_PHASE_TIMED_OUT, "limits.timeout elapsed"); err != nil {
		return true, err
	}
	s.emit(ctx, events.RunTimedOut(ref(r), r.Status.Attempt, r.Status.Steps))
	return true, nil
}

// permanent marks a problem that retrying cannot fix.
type permanent struct{ msg string }

func (p permanent) Error() string { return p.msg }

func permanentf(format string, args ...any) error { return permanent{fmt.Sprintf(format, args...)} }

// schedule resolves what a PENDING Run executes and starts its first attempt.
func (s *Scheduler) schedule(ctx context.Context, r *runs.Run) error {
	name, av, err := s.resolve(ctx, r)
	if err == nil {
		err = s.checkRunnable(av)
	}
	var eff *v1alpha1.EffectivePolicy
	if err == nil {
		eff, err = s.resolvePolicy(ctx, r, av)
	}
	var perm permanent
	if errors.As(err, &perm) {
		return s.fail(ctx, r, perm.msg)
	}
	if err != nil {
		return err
	}
	if what, subject, d := checkPolicy(eff, av); d != nil {
		if err := s.fail(ctx, r, d.Error()); err != nil {
			return err
		}
		s.emit(ctx, events.PolicyDenied(ref(r), 0, what, subject, d.Policy, d.Reason))
		return nil
	}
	now := s.cfg.Now()
	r.Status.Phase = v1alpha1.RunPhase_RUN_PHASE_SCHEDULING
	r.Status.Attempt = 1
	r.Status.Executor = s.executorName
	r.Status.AgentVersionRef = name
	r.Status.Policy = eff
	r.Status.Message = ""
	runs.SetCondition(r.Status, runs.ConditionAttemptStarted, "Scheduled", now)
	if err := runs.Save(ctx, s.resources, r); err != nil {
		return err
	}
	s.emit(ctx, events.RunScheduled(ref(r), name, s.executorName, 1, r.OnBehalfOf()))
	s.emitDeniedTools(ctx, r, av)
	return s.provision(ctx, r)
}

// resolvePolicy fixes the Policies that govern the Run (ADR-0009). A child
// Run is also governed by its parent's, so starting a child never escapes a
// rule. A missing Policy or parent fails the Run: it never means "no rules".
func (s *Scheduler) resolvePolicy(ctx context.Context, r *runs.Run, av *v1alpha1.AgentVersionSpec) (*v1alpha1.EffectivePolicy, error) {
	var parent *v1alpha1.EffectivePolicy
	if name := r.Spec.GetParentRunRef(); name != "" {
		p, err := runs.Get(ctx, s.resources, r.Resource.Colony, name)
		if errors.Is(err, store.ErrNotFound) {
			return nil, permanentf("the parent Run %q does not exist, so its Policies cannot be applied", name)
		}
		if err != nil {
			return nil, fmt.Errorf("scheduler: parent Run %s/%s: %w", r.Resource.Colony, name, err)
		}
		parent = p.Status.GetPolicy()
	}
	eff, err := policy.Resolve(ctx, s.resources, r.Resource.Colony, av, parent)
	if errors.Is(err, policy.ErrMissing) {
		return nil, permanent{err.Error()}
	}
	return eff, err
}

// checkPolicy refuses a Run whose model a Policy denies, whose limits are
// over a ceiling, or that asks for egress no Policy grants. It says what was refused, for the PolicyDenied Event.
func checkPolicy(eff *v1alpha1.EffectivePolicy, av *v1alpha1.AgentVersionSpec) (what, subject string, d *policy.Denial) {
	if m := av.GetModel(); m.GetProvider() != "" || m.GetName() != "" {
		if d := policy.CheckModel(eff, m.GetProvider(), m.GetName()); d != nil {
			return events.DeniedModel, m.GetProvider() + "/" + m.GetName(), d
		}
	}
	if d := policy.CheckLimits(eff, av.GetLimits()); d != nil {
		return events.DeniedLimit, "limits", d
	}
	if host, d := policy.CheckEgressAll(eff, av.GetRuntime().GetEgress()); d != nil {
		return events.DeniedEgress, host, d
	}
	return "", "", nil
}

// emitDeniedTools records each declared tool the Run's policy takes away, once,
// when the Run is scheduled. The Tool Broker leaves them out without a word.
func (s *Scheduler) emitDeniedTools(ctx context.Context, r *runs.Run, av *v1alpha1.AgentVersionSpec) {
	if len(r.Status.GetPolicy().GetPolicies()) == 0 {
		return
	}
	for _, tr := range av.GetTools() {
		res, err := s.resources.Get(ctx, "Tool", r.Resource.Colony, tr.GetName())
		if err != nil {
			continue
		}
		spec := &v1alpha1.ToolSpec{}
		if err := protojson.Unmarshal(res.Spec, spec); err != nil {
			continue
		}
		tools := []policy.Tool{{Name: tr.GetName(), RiskClass: spec.GetRiskClass()}}
		if spec.GetType() == v1alpha1.ToolType_TOOL_TYPE_MCP {
			tools = tools[:0]
			for _, remote := range strings.Split(tr.GetConfig()["tools"], ",") {
				if remote = strings.TrimSpace(remote); remote != "" {
					tools = append(tools, policy.Tool{Name: tr.GetName(), ServerTool: remote, RiskClass: spec.GetRiskClass()})
				}
			}
		}
		for _, t := range tools {
			if d := policy.CheckTool(r.Status.GetPolicy(), t); d != nil {
				s.emit(ctx, events.PolicyDenied(ref(r), r.Status.Attempt, events.DeniedTool, t.ModelName(), d.Policy, d.Reason))
			}
		}
	}
}

func (s *Scheduler) agentVersion(ctx context.Context, colony, name string) (*v1alpha1.AgentVersionSpec, error) {
	res, err := s.resources.Get(ctx, "AgentVersion", colony, name)
	if err != nil {
		return nil, fmt.Errorf("scheduler: AgentVersion %s/%s: %w", colony, name, err)
	}
	spec := &v1alpha1.AgentVersionSpec{}
	if err := protojson.Unmarshal(res.Spec, spec); err != nil {
		return nil, fmt.Errorf("scheduler: decode AgentVersion %s/%s: %w", colony, name, err)
	}
	return spec, nil
}

// resolve picks the AgentVersion a Run executes. spec.version names a version
// of the Run's Agent, by spec.version or by resource name. Without it, the
// Agent's current version is used, or its only one. It never guesses between
// several.
func (s *Scheduler) resolve(ctx context.Context, r *runs.Run) (string, *v1alpha1.AgentVersionSpec, error) {
	colony, agent, want := r.Resource.Colony, r.Spec.GetAgentRef(), r.Spec.GetVersion()

	versions := map[string]*v1alpha1.AgentVersionSpec{}
	opts := store.ListOptions{Colony: colony, PageSize: store.MaxPageSize}
	for {
		page, err := s.resources.List(ctx, "AgentVersion", opts)
		if err != nil {
			return "", nil, fmt.Errorf("scheduler: list AgentVersions: %w", err)
		}
		for _, res := range page.Items {
			spec := &v1alpha1.AgentVersionSpec{}
			if err := protojson.Unmarshal(res.Spec, spec); err != nil {
				return "", nil, fmt.Errorf("scheduler: decode AgentVersion %s/%s: %w", colony, res.Name, err)
			}
			if spec.GetAgent() == agent {
				versions[res.Name] = spec
			}
		}
		if page.NextPageToken == "" {
			break
		}
		opts.PageToken = page.NextPageToken
	}

	if want != "" {
		var matches []string
		for name, spec := range versions {
			if spec.GetVersion() == want {
				matches = append(matches, name)
			}
		}
		switch {
		case len(matches) == 1:
			return matches[0], versions[matches[0]], nil
		case len(matches) > 1:
			slices.Sort(matches)
			return "", nil, permanentf("version %q of Agent %q is ambiguous: %s", want, agent, strings.Join(matches, ", "))
		case versions[want] != nil:
			return want, versions[want], nil
		}
		return "", nil, permanentf("Agent %q has no version %q", agent, want)
	}

	res, err := s.resources.Get(ctx, "Agent", colony, agent)
	if err != nil {
		return "", nil, fmt.Errorf("scheduler: Agent %s/%s: %w", colony, agent, err)
	}
	status := &v1alpha1.AgentStatus{}
	if len(res.Status) > 0 {
		if err := protojson.Unmarshal(res.Status, status); err != nil {
			return "", nil, fmt.Errorf("scheduler: decode Agent %s/%s: %w", colony, agent, err)
		}
	}
	if current := status.GetCurrent(); current != "" {
		if versions[current] == nil {
			return "", nil, permanentf("the current version %q of Agent %q does not exist", current, agent)
		}
		return current, versions[current], nil
	}
	switch len(versions) {
	case 0:
		return "", nil, permanentf("Agent %q has no versions", agent)
	case 1:
		name := slices.Collect(maps.Keys(versions))[0]
		return name, versions[name], nil
	}
	return "", nil, permanentf("Agent %q has %d versions: set spec.version on the Run", agent, len(versions))
}

func (s *Scheduler) image(av *v1alpha1.AgentVersionSpec) string {
	if image := av.GetRuntime().GetImage(); image != "" {
		return image
	}
	return s.cfg.DefaultImage
}

func (s *Scheduler) checkRunnable(av *v1alpha1.AgentVersionSpec) error {
	if s.image(av) == "" {
		return permanentf("no Cell image: set spec.runtime.image on the AgentVersion or configure a default")
	}
	// AgentVersions stored before these were refused at apply.
	if av.GetLimits().GetMaxCost() != "" {
		return permanentf("limits.max_cost is not supported: there is no price table to enforce it with")
	}
	if av.GetLimits().GetMaxTokens() < 0 {
		return permanentf("limits.max_tokens must not be negative")
	}
	// Fail now, not after a Cell has been started for it.
	if m := av.GetModel(); s.cfg.ModelProviders != nil && (m.GetName() != "" || m.GetProvider() != "") {
		if m.GetName() == "" {
			return permanentf("spec.model.name is required with a model provider")
		}
		if !slices.Contains(s.cfg.ModelProviders, m.GetProvider()) {
			return permanentf("model provider %q is not configured on this Keeper", m.GetProvider())
		}
	}
	for name := range av.GetRuntime().GetEnv() {
		if strings.HasPrefix(strings.ToUpper(name), envPrefix) {
			return permanentf("spec.runtime.env may not set %q: names starting %s are reserved", name, envPrefix)
		}
	}
	return nil
}

func (s *Scheduler) retryDue(r *runs.Run) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.cfg.Now().Before(s.retryAt[r.Resource.UID])
}

func (s *Scheduler) retryLater(r *runs.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryAt[r.Resource.UID] = s.cfg.Now().Add(s.cfg.ProvisionRetry)
}

func (s *Scheduler) forget(r *runs.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.retryAt, r.Resource.UID)
}

func (s *Scheduler) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.cfg.CallTimeout)
}

// cells returns the Executor's Cells for one Run.
func (s *Scheduler) cells(ctx context.Context, r *runs.Run) ([]executor.CellInfo, error) {
	cctx, cancel := s.call(ctx)
	defer cancel()
	all, err := s.exec.List(cctx)
	if err != nil {
		return nil, fmt.Errorf("scheduler: list cells: %w", err)
	}
	return slices.DeleteFunc(all, func(c executor.CellInfo) bool { return c.ID.RunUID != r.Resource.UID }), nil
}

// stop kills a Cell and keeps it, with its logs.
func (s *Scheduler) stop(ctx context.Context, h executor.CellHandle) error {
	cctx, cancel := s.call(ctx)
	defer cancel()
	if err := s.exec.Signal(cctx, h, executor.SignalKill); err != nil && !errors.Is(err, executor.ErrNotFound) {
		return fmt.Errorf("scheduler: stop cell %s: %w", h.Ref, err)
	}
	return nil
}

func (s *Scheduler) destroy(ctx context.Context, h executor.CellHandle) error {
	cctx, cancel := s.call(ctx)
	defer cancel()
	if err := s.exec.Destroy(cctx, h); err != nil {
		return fmt.Errorf("scheduler: destroy cell %s: %w", h.Ref, err)
	}
	return nil
}

// provision creates the Cell for the Run's current attempt.
func (s *Scheduler) provision(ctx context.Context, r *runs.Run) error {
	if !s.retryDue(r) {
		return nil
	}
	attempt := r.Status.Attempt

	// Never let a second Cell of a Run come up while another may be alive.
	// Earlier Cells are stopped, not removed, so their logs stay readable.
	old, err := s.cells(ctx, r)
	if err != nil {
		return err
	}
	stopping := false
	for _, c := range old {
		if c.ID.Attempt == attempt {
			continue
		}
		switch c.Status.State {
		case executor.StateExited:
		case executor.StateIncomplete:
			// It never started, so it has no logs to keep.
			if err := s.destroy(ctx, c.Handle); err != nil {
				return err
			}
		default:
			if err := s.stop(ctx, c.Handle); err != nil {
				return err
			}
			// Signal does not wait. A later pass sees whether it stopped.
			stopping = true
		}
	}
	if stopping {
		return nil
	}

	av, err := s.agentVersion(ctx, r.Resource.Colony, r.Status.AgentVersionRef)
	if err != nil {
		return err
	}
	// Checked when the Run was scheduled; checked again before any Cell gets
	// a host, against the same stored policy.
	if host, d := policy.CheckEgressAll(r.Status.GetPolicy(), av.GetRuntime().GetEgress()); d != nil {
		return s.fail(ctx, r, fmt.Sprintf("egress to %s: %v", host, d))
	}
	token, err := s.issuer.Bootstrap(identity.RunGrant{
		Colony: r.Resource.Colony, Run: r.Resource.Name, Attempt: attempt,
		Agent: r.Spec.GetAgentRef(), AgentVersion: r.Status.AgentVersionRef,
		Session: r.Spec.GetSessionRef(), ParentRun: r.Spec.GetParentRunRef(),
		OnBehalfOf: r.OnBehalfOf(),
		TTL:        min(s.cfg.BootstrapTimeout+time.Minute, identity.MaxBootstrapTTL),
	})
	if err != nil {
		return fmt.Errorf("scheduler: bootstrap token: %w", err)
	}
	env := maps.Clone(av.GetRuntime().GetEnv())
	if env == nil {
		env = map[string]string{}
	}
	env[EnvKeeperURL] = s.cfg.KeeperURL
	env[EnvBootstrapToken] = token
	env[EnvColony] = r.Resource.Colony
	env[EnvRun] = r.Resource.Name
	env[EnvAttempt] = strconv.FormatInt(int64(attempt), 10)

	cctx, cancel := s.call(ctx)
	defer cancel()
	handle, err := s.exec.Provision(cctx, executor.CellSpec{
		ID: executor.CellID{
			Colony: r.Resource.Colony, Run: r.Resource.Name, RunUID: r.Resource.UID, Attempt: attempt,
		},
		Agent: r.Spec.GetAgentRef(), AgentVersion: r.Status.AgentVersionRef, OnBehalfOf: r.OnBehalfOf(),
		Image: s.image(av),
		Env:   env,
		Lane:  lane(r.Spec.GetExecutorHint(), av.GetRuntime().GetExecutor()),
		// Granted by the Run's stored policy when it was scheduled.
		EgressAllow: av.GetRuntime().GetEgress(),
	})
	switch {
	case err == nil || errors.Is(err, executor.ErrAlreadyExists):
		// Already existing means an earlier pass or process started it and
		// did not get to record it.
		return s.recordCell(ctx, r, handle, attempt)
	case errors.Is(err, executor.ErrInvalidSpec) || errors.Is(err, executor.ErrUnsupported):
		return s.fail(ctx, r, strings.ReplaceAll(err.Error(), token, "[redacted]"))
	case ctx.Err() != nil:
		return ctx.Err()
	}
	s.retryLater(r)
	message := truncate("provisioning failed: " + strings.ReplaceAll(err.Error(), token, "[redacted]"))
	s.log.Warn("provision failed", "colony", r.Resource.Colony, "run", r.Resource.Name, "attempt", attempt, "error", message)
	if r.Status.Message == message {
		return nil
	}
	r.Status.Message = message
	return runs.Save(ctx, s.resources, r)
}

// lane picks the Executor lane a Cell asks for: the Run's hint, else its
// AgentVersion's. Both are hints (ADR-0003): an Executor may ignore a lane
// it has no use for, and refuses one it cannot honour.
func lane(runHint, agentHint string) string {
	if runHint != "" {
		return runHint
	}
	return agentHint
}

var errSuperseded = errors.New("scheduler: the attempt moved on")

// recordCell stores the handle of an attempt's Cell. A fast Drone may have
// bootstrapped already, which is fine. If the attempt has ended instead, the
// sweep removes the Cell.
func (s *Scheduler) recordCell(ctx context.Context, r *runs.Run, h executor.CellHandle, attempt int32) error {
	_, err := runs.Update(ctx, s.resources, r.Resource.Colony, r.Resource.Name, func(cur *runs.Run) error {
		if cur.Status.Attempt != attempt || runs.Terminal(cur.Status.Phase) || cur.Status.CellRef != "" {
			return errSuperseded
		}
		cur.Status.CellRef = h.Ref
		if cur.Status.Phase == v1alpha1.RunPhase_RUN_PHASE_SCHEDULING {
			cur.Status.Message = ""
		}
		return nil
	})
	if errors.Is(err, errSuperseded) {
		return nil
	}
	if err != nil {
		return err
	}
	s.forget(r)
	s.emit(ctx, events.CellProvisioned(ref(r), h.Ref, attempt))
	return nil
}

// checkCell reports why the attempt's Cell is no longer working, or "" if it
// is. An Executor that cannot answer proves nothing, so that is an error.
func (s *Scheduler) checkCell(ctx context.Context, r *runs.Run) (string, error) {
	cctx, cancel := s.call(ctx)
	defer cancel()
	st, err := s.exec.Status(cctx, executor.CellHandle{Ref: r.Status.CellRef})
	switch {
	case errors.Is(err, executor.ErrNotFound):
		return "the Cell no longer exists", nil
	case err != nil:
		return "", fmt.Errorf("scheduler: cell status: %w", err)
	case st.State == executor.StateExited && st.OOMKilled:
		return "the Cell ran out of memory", nil
	case st.State == executor.StateExited:
		return fmt.Sprintf("the Cell exited with code %d without calling Finish", st.ExitCode), nil
	case st.State == executor.StateIncomplete:
		return "the Cell never started", nil
	}
	return "", nil
}

func (s *Scheduler) reconcileScheduling(ctx context.Context, r *runs.Run) error {
	started := s.since(runs.Since(r.Status, runs.ConditionAttemptStarted))
	if s.cfg.Now().Sub(started) > s.cfg.BootstrapTimeout {
		reason := "the Drone did not bootstrap in time"
		if r.Status.Message != "" {
			reason += " (" + r.Status.Message + ")"
		}
		return s.lose(ctx, r, reason)
	}
	if r.Status.CellRef == "" {
		return s.provision(ctx, r)
	}
	reason, err := s.checkCell(ctx, r)
	if err != nil || reason == "" {
		return err
	}
	return s.lose(ctx, r, reason)
}

func (s *Scheduler) reconcileRunning(ctx context.Context, r *runs.Run) error {
	cancelling := r.Spec.GetCancel()
	if cancelling && runs.Condition(r.Status, runs.ConditionCancelRequested) == nil {
		runs.SetCondition(r.Status, runs.ConditionCancelRequested, "SpecCancel", s.cfg.Now())
		return runs.Save(ctx, s.resources, r)
	}

	var reason string
	if r.Status.CellRef == "" {
		// The Drone bootstrapped before the handle was recorded. Provision
		// must not be used here: a new Cell could not bootstrap again.
		cells, err := s.cells(ctx, r)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(cells, func(c executor.CellInfo) bool { return c.ID.Attempt == r.Status.Attempt })
		if i >= 0 {
			return s.recordCell(ctx, r, cells[i].Handle, r.Status.Attempt)
		}
		reason = "the Cell no longer exists"
	} else {
		var err error
		if reason, err = s.checkCell(ctx, r); err != nil {
			// The Executor cannot tell. The Drone's own silence still counts.
			if s.silent(r) {
				return s.lose(ctx, r, "no heartbeat, and the Executor cannot report on the Cell")
			}
			return err
		}
	}

	if cancelling {
		// A cancelled Run is never given a new Cell.
		requested := s.since(runs.Since(r.Status, runs.ConditionCancelRequested))
		switch {
		case reason != "":
			return s.cancel(ctx, r, "cancelled")
		case s.cfg.Now().Sub(requested) > s.cfg.CancelGrace:
			return s.cancel(ctx, r, "cancelled; the Cell did not stop in time")
		}
		return nil
	}
	if reason == "" && s.silent(r) {
		reason = "no heartbeat"
	}
	if reason == "" {
		return nil
	}
	return s.lose(ctx, r, reason)
}

func (s *Scheduler) silent(r *runs.Run) bool {
	return s.cfg.Now().Sub(s.since(r.Status.GetLastHeartbeatAt().AsTime())) > s.cfg.HeartbeatTimeout
}

// lose ends the current attempt without a Finish: the Run gets another one,
// or fails when it has used them all. The sweep stops the old Cell, and
// provision will not create the next one before it has stopped.
func (s *Scheduler) lose(ctx context.Context, r *runs.Run, reason string) error {
	attempt, cell := r.Status.Attempt, r.Status.CellRef
	lost := events.CellLost(ref(r), cell, attempt, truncate(reason))
	if r.Spec.GetCancel() {
		if err := s.cancel(ctx, r, "cancelled"); err != nil {
			return err
		}
		s.emit(ctx, lost)
		return nil
	}
	if attempt >= s.cfg.MaxAttempts {
		if err := s.fail(ctx, r, fmt.Sprintf("gave up after %d attempts: %s", attempt, reason)); err != nil {
			return err
		}
		s.emit(ctx, lost)
		return nil
	}
	r.Status.Phase = v1alpha1.RunPhase_RUN_PHASE_SCHEDULING
	r.Status.Attempt = attempt + 1
	r.Status.CellRef = ""
	r.Status.LastHeartbeatAt = nil
	r.Status.Message = truncate(fmt.Sprintf("attempt %d lost: %s", attempt, reason))
	runs.SetCondition(r.Status, runs.ConditionAttemptStarted, "CellLost", s.cfg.Now())
	if err := runs.Save(ctx, s.resources, r); err != nil {
		return err
	}
	s.forget(r)
	s.log.Warn("cell lost", "colony", r.Resource.Colony, "run", r.Resource.Name, "attempt", attempt, "reason", reason)
	s.emit(ctx, lost)
	return nil
}

// sweep stops or removes every Cell that no unfinished attempt needs,
// including those left by an earlier process. The Executor only lists this
// hive's Cells.
func (s *Scheduler) sweep(ctx context.Context) error {
	cctx, cancel := s.call(ctx)
	defer cancel()
	cells, err := s.exec.List(cctx)
	if err != nil {
		return fmt.Errorf("scheduler: list cells: %w", err)
	}
	for _, c := range cells {
		// Each Run is read after the Cells were listed. An attempt is saved
		// before its Cell is created, so a listed Cell is never newer than
		// what is read here.
		action, err := s.disposition(ctx, c)
		switch {
		case err != nil:
		case action == removeCell:
			err = s.destroy(ctx, c.Handle)
		case action == stopCell:
			err = s.stop(ctx, c.Handle)
		}
		if err != nil && ctx.Err() == nil {
			s.log.Error("cell cleanup failed", "cell", c.Handle.Ref, "error", err)
		}
	}
	return nil
}

// cellAction is what the sweep does with a Cell.
type cellAction int

const (
	keepCell cellAction = iota
	stopCell
	removeCell
)

func (s *Scheduler) disposition(ctx context.Context, c executor.CellInfo) (cellAction, error) {
	r, err := runs.Get(ctx, s.resources, c.ID.Colony, c.ID.Run)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return removeCell, nil
	case err != nil:
		// Never destroy anything because the store could not be read.
		return keepCell, err
	case r.Resource.UID != c.ID.RunUID || c.ID.Attempt > r.Status.Attempt:
		return removeCell, nil
	case !runs.Terminal(r.Status.Phase):
		if c.ID.Attempt == r.Status.Attempt {
			return keepCell, nil
		}
		// An earlier attempt: keep its logs until the Run ends.
		switch c.Status.State {
		case executor.StateExited:
			return keepCell, nil
		case executor.StateIncomplete:
			return removeCell, nil
		}
		return stopCell, nil
	}

	ended := s.cfg.Now().Sub(r.Status.GetFinishedAt().AsTime())
	// A Drone that finished gets time to exit cleanly. A Run the Keeper
	// ended is stopped now.
	finished := c.ID.Attempt == r.Status.Attempt && runs.Condition(r.Status, runs.ConditionFinished) != nil
	switch {
	case c.Status.State == executor.StateRunning && finished && ended < s.cfg.ExitGrace:
		return keepCell, nil
	case ended >= s.cfg.CellRetention || c.Status.State == executor.StateIncomplete:
		return removeCell, nil
	case c.Status.State == executor.StateRunning:
		return stopCell, nil
	}
	return keepCell, nil
}

// truncate bounds a status message without splitting a character.
func truncate(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= maxMessageLen {
		return s
	}
	cut := maxMessageLen
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
