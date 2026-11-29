// Package identity issues and verifies hiveD's tokens (ADR-0002) and defines
// the Principal a request carries. It decides who a caller is; which RPCs a
// caller may use is decided by internal/api.
package identity

import (
	"context"
	"time"
)

// Kind says what sort of caller a Principal is. The zero value is not a
// valid kind and is authorized for nothing.
type Kind string

const (
	// KindOperator is a human or automation managing a hive. It may not act
	// as a Drone.
	KindOperator Kind = "operator"
	// KindBootstrap is the credential an Executor injects into a new Cell.
	// It is only good for DroneService/Bootstrap.
	KindBootstrap Kind = "bootstrap"
	// KindRun is a Run's identity, held by its Drone.
	KindRun Kind = "run"
	// KindInsecureDev is granted to every request, authenticated or not, when
	// the Keeper runs with insecure dev auth. No token can carry it.
	KindInsecureDev Kind = "insecure-dev"
)

// Principal is the caller identity attached to a request context.
type Principal struct {
	Kind    Kind
	Subject string
	// Colony confines the caller to one Colony. It is empty only for a
	// hive-wide operator and for insecure dev auth.
	Colony string
	// Run and Attempt are set for KindBootstrap and KindRun only.
	Run     string
	Attempt int32
	// ExpiresAt is when the credential stops working. It is zero for insecure
	// dev auth.
	ExpiresAt time.Time
}

type principalKey struct{}

// WithPrincipal returns a context carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFromContext returns the Principal attached to ctx, if any.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Verifier resolves a bearer token to the Principal it grants. bearerToken is
// empty when the request carried none.
type Verifier interface {
	Verify(ctx context.Context, bearerToken string) (Principal, error)
}

// InsecureDevVerifier accepts any token, including an empty one. It is for
// local development only and must be switched on explicitly.
type InsecureDevVerifier struct{}

// Verify implements Verifier.
func (InsecureDevVerifier) Verify(context.Context, string) (Principal, error) {
	return Principal{Kind: KindInsecureDev, Subject: "dev"}, nil
}

var _ Verifier = InsecureDevVerifier{}
