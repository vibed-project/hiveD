// Package mcpclient reaches MCP servers for the Tool Broker, using the
// official Go SDK behind the broker.ToolServer interface (ADR-0007).
//
// It is built so that a call is sent once. Nothing here retries, and the
// pieces of the SDK that could send a request again are switched off or never
// configured:
//
//   - The SDK's multi round-trip middleware, which answers a server's request
//     for more input and then sends the call again, is disabled. A server that
//     asks for input gets a tool error.
//   - The client declares no capabilities, so a server has no reason to ask
//     for sampling, elicitation or roots, and does not use the Tasks extension.
//   - No OAuth handler is set. The SDK sends a request again after it has
//     authorized a 401 or 403 answer, and only then. A Tool's credential is
//     a plain header the Broker chose, set on each request.
//   - Stream reconnects are off (MaxRetries is negative), so a broken stream
//     ends the call as an unknown outcome instead of resuming it.
//   - Redirects are not followed, because a 307 would resend the request body
//     to another place.
//   - Connections are not reused, so the Go HTTP client has no stale
//     connection to retry on.
//
// A session lasts for one operation: the Broker keeps no state about a
// server.
package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vibed-project/hiveD/internal/broker"
)

const maxListPages = 20

// codeRejectedByTransport is the code the SDK gives an error it made up
// locally when a request failed in transit. The server may have run the call.
const codeRejectedByTransport = -32005

// Client implements broker.ToolServer.
type Client struct {
	http    *http.Client
	name    string
	version string
}

// New returns a Client that identifies itself to servers as hiveD at version.
func New(version string) *Client {
	return &Client{
		name:    "hived-keeper",
		version: version,
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DisableKeepAlives:     true,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 0, // the caller's context bounds a call
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// WrapTransport puts wrap around the Client's transport, such as SPIFFE's
// mTLS for some endpoints (internal/spiffe). Call it before the first call.
func (c *Client) WrapTransport(wrap func(http.RoundTripper) http.RoundTripper) *Client {
	c.http.Transport = wrap(c.http.Transport)
	return c
}

func (c *Client) connect(ctx context.Context, t broker.Target) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: c.name, Version: c.version}, &mcp.ClientOptions{
		Capabilities:   &mcp.ClientCapabilities{},
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	httpClient := c.http
	if !t.Credential.IsZero() {
		// A copy for this operation only. Redirects stay off, so the header
		// never reaches another server.
		withCred := *c.http
		withCred.Transport = &credentialTransport{next: c.http.Transport, cred: t.Credential}
		httpClient = &withCred
	}
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             t.Endpoint,
		HTTPClient:           httpClient,
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// ListTools implements broker.ToolServer.
func (c *Client) ListTools(ctx context.Context, t broker.Target) ([]broker.ServerTool, error) {
	session, err := c.connect(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("mcpclient: connect: %w", err)
	}
	defer func() { _ = session.Close() }()

	var out []broker.ServerTool
	params := &mcp.ListToolsParams{}
	for range maxListPages {
		res, err := session.ListTools(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("mcpclient: list tools: %w", err)
		}
		for _, t := range res.Tools {
			schema, _ := asMap(t.InputSchema)
			out = append(out, broker.ServerTool{Name: t.Name, Description: t.Description, InputSchema: schema})
		}
		if res.NextCursor == "" {
			return out, nil
		}
		params = &mcp.ListToolsParams{Cursor: res.NextCursor}
	}
	return nil, errors.New("mcpclient: the server's tool list has too many pages")
}

// CallTool implements broker.ToolServer.
func (c *Client) CallTool(ctx context.Context, t broker.Target, name string, arguments map[string]any) (broker.CallResult, error) {
	session, err := c.connect(ctx, t)
	if err != nil {
		// Connect sends discover or initialize, never the call.
		return broker.CallResult{}, fmt.Errorf("%w: %w", broker.ErrNotSent, err)
	}
	defer func() { _ = session.Close() }()

	// From here on the call may have reached the server.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		var rpc *jsonrpc.Error
		// The SDK also reports a failed HTTP exchange as a JSON-RPC error, with
		// code -32005, and that includes a connection cut after the request was
		// sent. It is not an answer from the server.
		if errors.As(err, &rpc) && rpc.Code != codeRejectedByTransport {
			return broker.CallResult{}, &broker.RejectedError{Code: rpc.Code, Message: rpc.Message}
		}
		return broker.CallResult{}, fmt.Errorf("mcpclient: call %q: %w", name, err)
	}
	if res.NeedsInput() {
		return broker.CallResult{
			Content: map[string]any{
				"error":   "input_required",
				"message": "the tool asked for more input, which hiveD does not support; the call was not repeated",
			},
			IsError: true,
		}, nil
	}
	content := map[string]any{}
	if res.Content != nil {
		parts, err := asValue(res.Content)
		if err != nil {
			return broker.CallResult{}, fmt.Errorf("mcpclient: result content: %w", err)
		}
		content["content"] = parts
	}
	if res.StructuredContent != nil {
		sc, err := asValue(res.StructuredContent)
		if err != nil {
			return broker.CallResult{}, fmt.Errorf("mcpclient: structured content: %w", err)
		}
		content["structuredContent"] = sc
	}
	return broker.CallResult{Content: content, IsError: res.IsError}, nil
}

// credentialTransport sets a Target's credential on every request of one
// operation, replacing any value the SDK set.
type credentialTransport struct {
	next http.RoundTripper
	cred broker.Credential
}

func (t *credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// A RoundTripper must not change the request it was given.
	r := req.Clone(req.Context())
	r.Header.Set(t.cred.Header, t.cred.Value)
	return t.next.RoundTrip(r)
}

// asValue turns any JSON-marshalable value into plain JSON types.
func asValue(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func asMap(v any) (map[string]any, bool) {
	x, err := asValue(v)
	if err != nil {
		return nil, false
	}
	m, ok := x.(map[string]any)
	return m, ok
}

var _ broker.ToolServer = (*Client)(nil)
