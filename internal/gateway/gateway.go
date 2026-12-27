// Package gateway is the Model Gateway: the OpenAI-compatible endpoint a Drone
// calls for its model. Provider credentials stay here, in the Keeper.
//
// It is plain HTTP rather than a connect service, so it does not pass through
// the Keeper's authorization interceptor and enforces its own rules: only a
// Run token, only while its attempt is the Run's current one and running, only
// the model the Run's AgentVersion names, and only within the Run's token
// budget. The Run is taken from the token alone, so a request has no way to
// name another.
//
// Budget accounting assumes one Keeper replica. A Run has one call in flight
// at a time, which bounds how far it can overshoot limits.max_tokens: the
// reply is capped at what is left, so only the input of the last call can go
// past the limit.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

const (
	// BasePath is where the gateway is mounted. A Drone's OpenAI base URL is
	// the Keeper's URL followed by it.
	BasePath = "/v1"
	// CompletionsPath is the only endpoint.
	CompletionsPath = BasePath + "/chat/completions"

	maxRequestBytes = 4 << 20
	// DefaultCallTimeout bounds one provider call.
	DefaultCallTimeout = 5 * time.Minute
	recordTimeout      = 10 * time.Second
	// maxCountPerCall rejects absurd provider counts that could overflow.
	maxCountPerCall = int64(1) << 40
)

// Config configures a Gateway.
type Config struct {
	// Providers by the name AgentVersion.spec.model.provider uses.
	Providers map[string]Provider
	// MaxTokensField is the field used to cap a reply when the Cell set no
	// limit itself: "max_tokens" (the default) or "max_completion_tokens".
	MaxTokensField string
	CallTimeout    time.Duration
	// Events, if set, receives a PolicyDenied Event for each model call a
	// Policy refuses.
	Events store.EventStore
	// Authorizer decides whether a Run may call its model. Nil means
	// authz.Local: the Run's effective Policy alone.
	Authorizer authz.Authorizer
	// RunTokens names the providers that get a Run token instead of their
	// key, by provider, with the audience to mint it for: routeD's
	// run-token mode wants one for "routed" (vibeD ADR-0003). Issuer mints
	// them, and must be set when RunTokens is not empty.
	RunTokens map[string]string
	Issuer    RunTokenIssuer
}

// RunTokenIssuer mints the Run tokens the Gateway presents for a Run.
type RunTokenIssuer interface {
	RunFor(g identity.RunGrant, audience string) (string, error)
}

// Gateway serves model calls.
type Gateway struct {
	cfg       Config
	verifier  identity.Verifier
	resources store.ResourceStore
	usage     store.UsageStore
	log       *slog.Logger

	mu       sync.Mutex
	inFlight map[string]bool // by Run UID
}

// New returns a Gateway.
func New(cfg Config, verifier identity.Verifier, resources store.ResourceStore, usage store.UsageStore, log *slog.Logger) (*Gateway, error) {
	if len(cfg.Providers) == 0 {
		return nil, errors.New("gateway: at least one provider is required")
	}
	switch cfg.MaxTokensField {
	case "":
		cfg.MaxTokensField = "max_tokens"
	case "max_tokens", "max_completion_tokens":
	default:
		return nil, fmt.Errorf("gateway: unknown max tokens field %q", cfg.MaxTokensField)
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = DefaultCallTimeout
	}
	if cfg.Authorizer == nil {
		cfg.Authorizer = authz.Local{}
	}
	for name, aud := range cfg.RunTokens {
		if _, ok := cfg.Providers[name]; !ok {
			return nil, fmt.Errorf("gateway: run tokens for the unknown provider %q", name)
		}
		if aud == identity.AudienceKeeper || !identity.ValidAudience(aud) {
			return nil, fmt.Errorf("gateway: run tokens for provider %q: audience %q is not a service of the token contract", name, aud)
		}
		if cfg.Issuer == nil {
			return nil, errors.New("gateway: run tokens need an issuer")
		}
	}
	return &Gateway{cfg: cfg, verifier: verifier, resources: resources, usage: usage, log: log, inFlight: map[string]bool{}}, nil
}

// apiError is a refusal, written the way OpenAI-compatible clients expect.
type apiError struct {
	status     int
	kind, code string
	message    string
	retryAfter string
}

// Error codes a Drone can act on.
const (
	CodeBudgetExhausted = "run_token_budget_exhausted"
	CodeCallInProgress  = "call_in_progress"
	CodeAttemptEnded    = "attempt_not_current"
	CodeRunCancelled    = "run_cancelled"
	CodeModelNotAllowed = "model_not_allowed"
)

func refuse(status int, kind, code, message string) *apiError {
	return &apiError{status: status, kind: kind, code: code, message: message}
}

var errInternal = refuse(http.StatusInternalServerError, "server_error", "internal_error", "the gateway failed")

func write(w http.ResponseWriter, e *apiError) {
	w.Header().Set("Content-Type", "application/json")
	if e.retryAfter != "" {
		w.Header().Set("Retry-After", e.retryAfter)
	}
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"message": e.message, "type": e.kind, "code": e.code,
	}})
}

// ServeHTTP implements http.Handler.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, failure := g.serve(w, r)
	if failure != nil {
		write(w, failure)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The provider's JSON, passed to an API client and never rendered.
	_, _ = w.Write(body) //nolint:gosec // G705: not HTML
}

// authenticate accepts only a Run token. There is no anonymous or
// development mode: usage must belong to a Run.
func (g *Gateway) authenticate(r *http.Request) (identity.Principal, *apiError) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	p, err := g.verifier.Verify(r.Context(), strings.TrimSpace(token))
	if err != nil {
		g.log.Info("model call authentication failed", "error", err)
		return p, refuse(http.StatusUnauthorized, "authentication_error", "invalid_api_key", "missing or invalid bearer token")
	}
	if p.Kind != identity.KindRun || p.Run == "" || p.Colony == "" || p.Attempt < 1 {
		return p, refuse(http.StatusForbidden, "permission_error", "run_token_required", "only a Run token may call models")
	}
	return p, nil
}

// activeRun loads the token's Run and checks that this attempt may still
// spend.
func (g *Gateway) activeRun(ctx context.Context, p identity.Principal) (*runs.Run, *apiError) {
	ended := refuse(http.StatusForbidden, "permission_error", CodeAttemptEnded, "this attempt is not the Run's current, running one")
	run, err := runs.Get(ctx, g.resources, p.Colony, p.Run)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ended
	}
	if err != nil {
		g.log.Error("model call: load run", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, errInternal
	}
	s := run.Status
	if s.Attempt != p.Attempt || s.BootstrappedAttempt != p.Attempt || !runs.Active(s.Phase) {
		return nil, ended
	}
	if run.Spec.GetCancel() {
		return nil, refuse(http.StatusForbidden, "permission_error", CodeRunCancelled, "the Run is cancelled")
	}
	return run, nil
}

// spec returns the frozen AgentVersion the Run executes.
func (g *Gateway) spec(ctx context.Context, run *runs.Run) (*v1alpha1.AgentVersionSpec, error) {
	res, err := g.resources.Get(ctx, "AgentVersion", run.Resource.Colony, run.Status.AgentVersionRef)
	if err != nil {
		return nil, err
	}
	spec := &v1alpha1.AgentVersionSpec{}
	if err := protojson.Unmarshal(res.Spec, spec); err != nil {
		return nil, err
	}
	// The Run's limits are the AgentVersion's under its Policies' ceilings.
	return policy.WithLimits(run.Status.GetPolicy(), spec), nil
}

// claim lets one call per Run run at a time.
func (g *Gateway) claim(uid string) (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight[uid] {
		return nil, false
	}
	g.inFlight[uid] = true
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.inFlight, uid)
	}, true
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) ([]byte, *apiError) {
	if r.Method != http.MethodPost {
		return nil, refuse(http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "use POST")
	}
	// Authentication and the Run come first, so that nobody else can make the
	// Keeper read a large body.
	p, failure := g.authenticate(r)
	if failure != nil {
		return nil, failure
	}
	if _, failure := g.activeRun(r.Context(), p); failure != nil {
		return nil, failure
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, refuse(http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large",
				fmt.Sprintf("the request is larger than %d bytes", maxRequestBytes))
		}
		return nil, refuse(http.StatusBadRequest, "invalid_request_error", "unreadable_request", "the request could not be read")
	}
	request, err := decodeRequest(raw)
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
	}

	// Reading the body took time: look again, then hold the Run's one slot
	// from the budget check until the usage is recorded.
	run, failure := g.activeRun(r.Context(), p)
	if failure != nil {
		return nil, failure
	}
	uid := run.Resource.UID
	release, ok := g.claim(uid)
	if !ok {
		busy := refuse(http.StatusTooManyRequests, "rate_limit_error", CodeCallInProgress, "this Run already has a model call in progress")
		busy.retryAfter = "1"
		return nil, busy
	}
	defer release()

	spec, err := g.spec(r.Context(), run)
	if err != nil {
		g.log.Error("model call: load AgentVersion", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, errInternal
	}
	model := spec.GetModel()
	if model.GetName() == "" {
		return nil, refuse(http.StatusForbidden, "permission_error", CodeModelNotAllowed, "this Run's AgentVersion names no model")
	}
	if err := checkRequest(request, model.GetName()); err != nil {
		var wrong *modelError
		if errors.As(err, &wrong) {
			return nil, refuse(http.StatusForbidden, "permission_error", CodeModelNotAllowed, err.Error())
		}
		return nil, refuse(http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
	}
	// The Scheduler already refused a Run whose model a Policy denies; this
	// is the check at the point of use (ADR-0009), narrowed by a PDP when
	// one is configured.
	subject := authz.RunSubject(run.Resource.Colony, run.Resource.Name, run.Spec.GetAgentRef(), run.Status.GetAgentVersionRef(),
		p.Attempt, run.OnBehalfOf())
	if d := g.cfg.Authorizer.Evaluate(r.Context(), authz.ModelRequest(subject, model.GetProvider(), model.GetName(), run.Status.GetPolicy())).Denial; d != nil {
		if g.cfg.Events != nil {
			e := events.PolicyDenied(events.Ref{Colony: p.Colony, Run: p.Run}, p.Attempt, events.DeniedModel,
				model.GetProvider()+"/"+model.GetName(), d.Policy, d.Reason)
			if _, err := g.cfg.Events.Append(context.WithoutCancel(r.Context()), e); err != nil {
				g.log.Warn("model call: append PolicyDenied", "colony", p.Colony, "run", p.Run, "error", err)
			}
		}
		return nil, refuse(http.StatusForbidden, "permission_error", CodeModelNotAllowed, d.Error())
	}
	if err := applyParams(request, model.GetParams()); err != nil {
		return nil, refuse(http.StatusBadRequest, "invalid_request_error", "invalid_model_params", err.Error())
	}
	provider, ok := g.cfg.Providers[model.GetProvider()]
	if !ok {
		return nil, refuse(http.StatusBadRequest, "invalid_request_error", "provider_not_configured",
			"the AgentVersion's model provider is not configured on this Keeper")
	}

	limits := spec.GetLimits()
	if limits.GetMaxCost() != "" {
		return nil, refuse(http.StatusForbidden, "permission_error", "max_cost_not_supported",
			"limits.max_cost cannot be enforced: this Keeper has no price table")
	}
	if limit := limits.GetMaxTokens(); limit > 0 {
		used, err := g.usage.GetUsage(r.Context(), uid)
		if err != nil {
			g.log.Error("model call: read usage", "colony", p.Colony, "run", p.Run, "error", err)
			return nil, errInternal
		}
		if used.TotalTokens >= limit {
			return nil, refuse(http.StatusForbidden, "budget_exceeded", CodeBudgetExhausted,
				fmt.Sprintf("the Run has used %d of its %d tokens", used.TotalTokens, limit))
		}
		clampOutput(request, limit-used.TotalTokens, g.cfg.MaxTokensField)
	}

	outbound, err := json.Marshal(request)
	if err != nil {
		return nil, errInternal
	}

	// The call is not tied to the Cell's connection. A Cell that hung up just
	// before the reply would otherwise get the provider's work uncounted.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), g.cfg.CallTimeout)
	defer cancel()
	if aud, ok := g.cfg.RunTokens[model.GetProvider()]; ok {
		// The provider learns which Run calls, and for whom, from a token
		// minted for it alone. The Cell never sees it.
		tok, err := g.cfg.Issuer.RunFor(identity.RunGrant{
			Colony: run.Resource.Colony, Run: run.Resource.Name, Attempt: p.Attempt,
			Agent: run.Spec.GetAgentRef(), AgentVersion: run.Status.GetAgentVersionRef(),
			OnBehalfOf: run.OnBehalfOf(), TTL: g.cfg.CallTimeout + time.Minute,
		}, aud)
		if err != nil {
			g.log.Error("gateway: mint a run token for the provider", "provider", model.GetProvider(), "error", err)
			return nil, errInternal
		}
		ctx = WithBearer(ctx, tok)
	}
	reply, callErr := provider.Complete(ctx, outbound)

	if callErr != nil {
		if errors.Is(callErr, ErrMayBeBilled) {
			// Nothing says what was used, so count the input at its upper
			// bound of a token per byte.
			if err := g.record(r.Context(), run, TokenCount{Input: int64(len(outbound))}); err != nil {
				g.log.Error("model call: usage lost", "colony", p.Colony, "run", p.Run, "error", err)
			}
		}
		g.log.Warn("model call failed", "colony", p.Colony, "run", p.Run, "provider", model.GetProvider(), "error", callErr)
		return nil, providerFailure(callErr)
	}

	count, reported := tokens(reply.Usage)
	if !reported {
		// Without a count the budget would not move. A token is at least a
		// byte, so the sizes are an upper bound.
		count = TokenCount{Input: int64(len(outbound)), Output: int64(len(reply.Body))}
		g.log.Warn("provider reported no usable token count; counting bytes", "colony", p.Colony, "run", p.Run, "provider", model.GetProvider())
	}
	// A reply whose cost cannot be recorded is withheld, or it would be free.
	if err := g.record(r.Context(), run, count); err != nil {
		g.log.Error("model call: record usage", "colony", p.Colony, "run", p.Run, "error", err)
		return nil, errInternal
	}
	return reply.Body, nil
}

// tokens validates a provider's count. A total smaller than its parts is
// replaced by their sum.
func tokens(c *TokenCount) (TokenCount, bool) {
	if c == nil || c.Input < 0 || c.Output < 0 || c.Total < 0 ||
		c.Input > maxCountPerCall || c.Output > maxCountPerCall || c.Total > maxCountPerCall {
		return TokenCount{}, false
	}
	out := *c
	out.Total = max(out.Total, out.Input+out.Output)
	return out, out.Total > 0
}

func saturate(n int64) int64 { return min(n, math.MaxInt64/2) }

// record adds a call to the Run's ledger, then copies the totals into its
// status for operators. Only the ledger decides budgets.
func (g *Gateway) record(parent context.Context, run *runs.Run, c TokenCount) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), recordTimeout)
	defer cancel()
	total := max(c.Total, c.Input+c.Output)
	used, err := g.usage.AddUsage(ctx, run.Resource.UID, run.Resource.Colony, run.Resource.Name,
		store.Usage{InputTokens: saturate(c.Input), OutputTokens: saturate(c.Output), TotalTokens: saturate(total), Calls: 1})
	if err != nil {
		return err
	}
	_, err = runs.Update(ctx, g.resources, run.Resource.Colony, run.Resource.Name, func(cur *runs.Run) error {
		if cur.Status.GetTokens().GetTotal() >= used.TotalTokens {
			return errUpToDate
		}
		cur.Status.Tokens = &v1alpha1.TokenUsage{Input: used.InputTokens, Output: used.OutputTokens, Total: used.TotalTokens}
		return nil
	})
	if err != nil && !errors.Is(err, errUpToDate) {
		g.log.Warn("model call: update run status", "colony", run.Resource.Colony, "run", run.Resource.Name, "error", err)
	}
	return nil
}

var errUpToDate = errors.New("gateway: status already current")

// providerFailure says what a Cell may know about a failed call.
func providerFailure(err error) *apiError {
	var pe *ProviderError
	if !errors.As(err, &pe) {
		return refuse(http.StatusBadGateway, "server_error", "provider_unavailable", "the model provider did not answer")
	}
	code := pe.Code
	if code == "" {
		code = "provider_error"
	}
	kind := pe.Type
	if kind == "" {
		kind = "provider_error"
	}
	switch pe.Status {
	case http.StatusTooManyRequests:
		e := refuse(http.StatusTooManyRequests, kind, code, "the model provider is rate limiting")
		e.retryAfter = pe.RetryAfter
		return e
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return refuse(pe.Status, kind, code, "the model provider refused the request")
	default:
		// Credential and configuration problems are the operator's. The Cell
		// learns only that the provider failed.
		return refuse(http.StatusBadGateway, "server_error", "provider_unavailable", "the model provider failed")
	}
}
