package gateway

import (
	"context"
	"errors"
	"fmt"
)

// Provider calls a model. The request it is given has been checked.
type Provider interface {
	// Complete makes one non-streaming chat completion call.
	Complete(ctx context.Context, request []byte) (Response, error)
}

// Response is a provider's successful reply.
type Response struct {
	// Body is the OpenAI-compatible reply, passed to the Cell as it is.
	Body []byte
	// Usage is nil when the provider did not report it.
	Usage *TokenCount
}

// TokenCount is what a provider says one call used.
type TokenCount struct {
	Input, Output, Total int64
}

// ProviderError is a call the provider refused. It carries only what is safe
// to show a Cell: a provider's message can quote the credential it rejected.
type ProviderError struct {
	Status int
	// Code and Type are the provider's short error identifiers, or empty.
	Code, Type string
	RetryAfter string
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("gateway: provider returned %d (type %q, code %q)", e.Status, e.Type, e.Code)
}

// ErrMayBeBilled marks a failed call the provider may still have carried out,
// such as one that timed out after it was sent.
var ErrMayBeBilled = errors.New("gateway: the provider may have run the call")
