package broker

import (
	"context"
	"errors"
	"fmt"
)

// ServerTool is a tool an MCP server offers.
type ServerTool struct {
	Name        string
	Description string
	// InputSchema is the JSON Schema of the arguments.
	InputSchema map[string]any
}

// CallResult is what a tool server answered to a call.
type CallResult struct {
	// Content is the answer as JSON-compatible values.
	Content map[string]any
	// IsError is true when the tool reported a failure of its own. The call
	// ran.
	IsError bool
}

// Target is a tool server and the credential every request to it carries.
type Target struct {
	Endpoint   string
	Credential Credential
}

// ToolServer reaches MCP servers. The Broker owns every decision about
// whether a call may be sent and whether it may be sent again; an
// implementation must never send a call twice, retry it, or follow a redirect
// that would resend it.
type ToolServer interface {
	// ListTools returns the tools a server offers.
	ListTools(ctx context.Context, t Target) ([]ServerTool, error)
	// CallTool calls one tool and returns what the server answered. Its
	// errors tell the Broker how far the call got:
	//
	//   - An error wrapping ErrNotSent: the call was never sent.
	//   - A *RejectedError: the server answered with a protocol error. A failure
	//     of the connection is not one: it says nothing about whether the call
	//     ran.
	//   - Any other error: the call may have been sent, and may have run.
	//
	// A Target's credential is set on every HTTP request of the operation and
	// must not be logged or put into an error.
	CallTool(ctx context.Context, t Target, name string, arguments map[string]any) (CallResult, error)
}

// ErrNotSent is wrapped by errors for calls that were certainly never sent,
// such as a server that could not be reached.
var ErrNotSent = errors.New("broker: the call was not sent")

// RejectedError means the server answered the call with a protocol error, such
// as an unknown tool or bad arguments. It is not a tool failure: a tool that
// fails answers with IsError.
type RejectedError struct {
	Code    int64
	Message string
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("broker: the tool server answered the call with an error (code %d): %s", e.Code, e.Message)
}
