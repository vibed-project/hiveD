package drone

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// Tokens holds the credentials a Drone sends. The bootstrap token is replaced
// by the identity token once Bootstrap has succeeded, and either token may be
// refreshed by a Heartbeat.
type Tokens struct {
	mu     sync.RWMutex
	bearer string
	memory string
}

// NewTokens starts with the bootstrap token.
func NewTokens(bootstrap string) *Tokens { return &Tokens{bearer: bootstrap} }

// Bearer returns the token for Keeper calls.
func (t *Tokens) Bearer() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.bearer
}

// Memory returns the capability token for mindD.
func (t *Tokens) Memory() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.memory
}

// SetBearer replaces the Keeper token.
func (t *Tokens) SetBearer(v string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bearer = v
}

// SetMemory replaces the mindD token.
func (t *Tokens) SetMemory(v string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.memory = v
}

// Interceptor sends the current Keeper token with every call.
func (t *Tokens) Interceptor() connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+t.Bearer())
			return next(ctx, req)
		}
	})
}

// Backoff paces retries.
type Backoff struct {
	Min, Max time.Duration
}

func (b Backoff) normalized() Backoff {
	if b.Min <= 0 {
		b.Min = 200 * time.Millisecond
	}
	if b.Max < b.Min {
		b.Max = 10 * time.Second
		if b.Max < b.Min {
			b.Max = b.Min
		}
	}
	return b
}

// delay returns the wait before retry number n, counting from 0.
func (b Backoff) delay(n int) time.Duration {
	d := b.Min
	for range n {
		d *= 2
		if d >= b.Max {
			return b.Max
		}
	}
	return min(d, b.Max)
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-t.C:
		return nil
	}
}

// transient reports whether a Keeper call failed in a way that asking again
// can fix: the Keeper is away or busy, or the answer did not arrive.
func transient(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeUnknown, connect.CodeResourceExhausted:
		return true
	}
	return false
}

var (
	// errCancelled and errReplaced are the reasons the loop is stopped. In both
	// the Drone exits without calling Finish.
	errCancelled = errors.New("drone: the Run was cancelled")
	errReplaced  = errors.New("drone: this Cell has been replaced")
)
