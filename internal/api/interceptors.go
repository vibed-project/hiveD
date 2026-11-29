package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/vibed-project/hiveD/internal/identity"
)

var rpcTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "hived_keeper_rpc_total",
	Help: "Total connect-go RPCs handled by the Keeper, by procedure and status code.",
}, []string{"procedure", "code"})

// serverInterceptor is the single connect.Interceptor mounted on every
// Keeper service: it authenticates (identity.Verifier), authorizes (see
// authz.go), recovers panics as CodeInternal instead of
// crashing the process, logs, and records the hived_keeper_rpc_total
// metric. One implementation covers unary and streaming RPCs so this
// logic exists exactly once.
type serverInterceptor struct {
	logger   *slog.Logger
	verifier identity.Verifier
}

func newServerInterceptor(logger *slog.Logger, verifier identity.Verifier) *serverInterceptor {
	return &serverInterceptor{logger: logger, verifier: verifier}
}

func (si *serverInterceptor) authenticate(ctx context.Context, procedure, authHeader string) (context.Context, identity.Principal, error) {
	principal, err := si.verifier.Verify(ctx, bearerToken(authHeader))
	if err != nil {
		// The reason stays in the Keeper's log: an unauthenticated caller
		// learns nothing about why its token was refused.
		si.logger.Info("authentication failed", "procedure", procedure, "error", err)
		return ctx, identity.Principal{}, connect.NewError(connect.CodeUnauthenticated,
			errors.New("api: missing or invalid bearer token"))
	}
	return identity.WithPrincipal(ctx, principal), principal, nil
}

// bearerToken returns the credential from an Authorization header, or "" if
// the header does not use the Bearer scheme.
func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (si *serverInterceptor) observe(procedure string, err error) {
	code := "ok"
	if err != nil {
		code = connect.CodeOf(err).String()
	}
	rpcTotal.WithLabelValues(procedure, code).Inc()
}

func (si *serverInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (resp connect.AnyResponse, err error) {
		procedure := req.Spec().Procedure
		defer func() {
			if r := recover(); r != nil {
				err = connect.NewError(connect.CodeInternal, fmt.Errorf("panic: %v", r))
				si.logger.Error("panic in rpc handler", "procedure", procedure, "panic", r)
			}
			si.observe(procedure, err)
		}()

		ctx, principal, authErr := si.authenticate(ctx, procedure, req.Header().Get("Authorization"))
		if authErr != nil {
			return nil, authErr
		}
		if err := authorizeUnary(principal, procedure, req.Any()); err != nil {
			return nil, err
		}

		start := time.Now()
		resp, err = next(ctx, req)
		si.logger.Debug("rpc", "procedure", procedure, "duration", time.Since(start), "error", err)
		return resp, err
	}
}

func (si *serverInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next // this Keeper never acts as a connect client; passthrough satisfies the interface.
}

func (si *serverInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) (err error) {
		procedure := conn.Spec().Procedure
		defer func() {
			if r := recover(); r != nil {
				err = connect.NewError(connect.CodeInternal, fmt.Errorf("panic: %v", r))
				si.logger.Error("panic in streaming rpc handler", "procedure", procedure, "panic", r)
			}
			si.observe(procedure, err)
		}()

		ctx, principal, authErr := si.authenticate(ctx, procedure, conn.RequestHeader().Get("Authorization"))
		if authErr != nil {
			return authErr
		}
		if err := authorizeStream(principal, procedure); err != nil {
			return err
		}

		start := time.Now()
		err = next(ctx, conn)
		si.logger.Debug("rpc stream ended", "procedure", procedure, "duration", time.Since(start), "error", err)
		return err
	}
}

var _ connect.Interceptor = (*serverInterceptor)(nil)
