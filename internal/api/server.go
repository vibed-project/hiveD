package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"connectrpc.com/connect"

	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// ReadyFunc reports whether the Keeper is ready to serve (e.g. the
// database pool is reachable). Returning an error fails /readyz.
type ReadyFunc func(ctx context.Context) error

// Option adds an optional service to the Keeper's API.
type Option func(*options)

type options struct {
	drone     *DroneHandler
	gateway   http.Handler
	broker    v1alpha1connect.ToolBrokerServiceHandler
	logs      LogSource
	approvals store.ApprovalStore
	login     *LoginInfo
	wellKnown map[string]http.HandlerFunc
}

// WithWellKnown serves h at path, without authentication. Only public
// documents belong there.
func WithWellKnown(path string, h http.HandlerFunc) Option {
	return func(o *options) {
		if o.wellKnown == nil {
			o.wellKnown = map[string]http.HandlerFunc{}
		}
		o.wellKnown[path] = h
	}
}

// LoginInfo is how `hived login` signs in to this Keeper, published at
// LoginPath. Nothing in it is secret.
type LoginInfo struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"client_id"`
	Audience string   `json:"audience"`
	Scopes   []string `json:"scopes"`
}

// LoginPath serves LoginInfo without authentication, when OIDC is on.
const LoginPath = "/.well-known/hived-login.json"

// WithLogin publishes how to sign in with OIDC.
func WithLogin(l LoginInfo) Option {
	return func(o *options) { o.login = &l }
}

// WithApprovals serves ApprovalService from the given store. Only operators
// may call it (authz.go).
func WithApprovals(as store.ApprovalStore) Option {
	return func(o *options) { o.approvals = as }
}

// WithRunLogs serves RunService.Logs from the Executor's Cells. Without it
// Logs returns Unimplemented.
func WithRunLogs(src LogSource) Option {
	return func(o *options) { o.logs = src }
}

// WithToolBroker serves ToolBrokerService. Only a Cell's Run token may call
// it (authz.go).
func WithToolBroker(h v1alpha1connect.ToolBrokerServiceHandler) Option {
	return func(o *options) { o.broker = h }
}

// WithModelGateway serves the Model Gateway. It authenticates and authorizes
// its own requests: the interceptor covers only the connect services.
func WithModelGateway(h http.Handler) Option {
	return func(o *options) { o.gateway = h }
}

// WithDroneService serves DroneService. Only a Keeper that runs a Scheduler
// has Cells to serve.
func WithDroneService(h *DroneHandler) Option {
	return func(o *options) { o.drone = h }
}

// NewHandler builds the Keeper's API mux: the resource connect-go
// services plus /healthz and /readyz. /metrics is intentionally not mounted here —
// see internal/obs and cmd/keeper, which serve it on a separate port so
// scraping never shares a listener with application traffic.
//
// The returned handler expects to be served by an *http.Server with its
// Protocols field configured for unencrypted HTTP/2 (see cmd/keeper), so
// gRPC works without TLS in the compose dev stack.
func NewHandler(rs store.ResourceStore, es store.EventStore, verifier identity.Verifier, logger *slog.Logger, ready ReadyFunc, opts ...Option) http.Handler {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	interceptor := connect.WithHandlerOptions(
		connect.WithInterceptors(newServerInterceptor(logger, verifier)),
		// Applies before authentication, which only runs once a request has
		// been read.
		connect.WithReadMaxBytes(maxRequestBytes),
	)

	mux := http.NewServeMux()
	mux.Handle(v1alpha1connect.NewColonyServiceHandler(NewColonyHandler(rs), interceptor))
	mux.Handle(v1alpha1connect.NewAgentServiceHandler(NewAgentHandler(rs), interceptor))
	mux.Handle(v1alpha1connect.NewAgentVersionServiceHandler(NewAgentVersionHandler(rs), interceptor))
	runHandler := NewRunHandler(rs)
	if o.logs != nil {
		runHandler.WithRunLogs(o.logs)
	}
	mux.Handle(v1alpha1connect.NewRunServiceHandler(runHandler, interceptor))
	mux.Handle(v1alpha1connect.NewToolServiceHandler(NewToolHandler(rs), interceptor))
	mux.Handle(v1alpha1connect.NewPolicyServiceHandler(NewPolicyHandler(rs), interceptor))
	mux.Handle(v1alpha1connect.NewEventServiceHandler(NewEventHandler(es, rs), interceptor))
	if o.approvals != nil {
		mux.Handle(v1alpha1connect.NewApprovalServiceHandler(NewApprovalHandler(rs, o.approvals, es), interceptor))
	}

	if o.drone != nil {
		mux.Handle(v1alpha1connect.NewDroneServiceHandler(o.drone, interceptor, connect.WithReadMaxBytes(maxDroneRequestBytes)))
	}

	if o.broker != nil {
		mux.Handle(v1alpha1connect.NewToolBrokerServiceHandler(o.broker, interceptor, connect.WithReadMaxBytes(maxDroneRequestBytes)))
	}

	if o.gateway != nil {
		mux.Handle(gateway.CompletionsPath, o.gateway)
	}

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			if err := ready(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "error": err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})

	for path, h := range o.wellKnown {
		mux.HandleFunc("GET "+path, h)
	}
	if o.login != nil {
		mux.HandleFunc("GET "+LoginPath, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, o.login)
		})
	}

	// Only public halves are served, so verifiers can follow a key rotation.
	if p, ok := verifier.(keyPublisher); ok {
		mux.HandleFunc("GET "+KeysPath, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string][]identity.PublicKey{"keys": p.PublicKeys()})
		})
	}

	return mux
}

// maxRequestBytes bounds one request message on every resource service.
const maxRequestBytes = 4 << 20

// KeysPath serves the Keeper's trusted public keys without authentication.
const KeysPath = "/.well-known/hived-keys.json"

type keyPublisher interface{ PublicKeys() []identity.PublicKey }

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
