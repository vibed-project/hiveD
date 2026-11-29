// Package memory is hiveD's use of mindD, its default memory service
// (ADR-0004): the client generated from mindD's vendored API
// (third_party/mindd), and the layout that says where a Run's memory lives and
// what its token allows.
package memory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"connectrpc.com/connect"

	"github.com/vibed-project/hiveD/gen/mindd/episodic/v1/episodicv1connect"
	"github.com/vibed-project/hiveD/gen/mindd/kv/v1/kvv1connect"
)

// capabilityHeader carries the capability token on every mindD call.
const capabilityHeader = "x-mindd-capability"

// TokenSource returns the capability token to send now. It is asked before
// every call, so a refreshed token takes effect at once. It must be safe for
// concurrent use.
type TokenSource func() string

// Client calls the mindD blocks hiveD uses.
type Client struct {
	KV       kvv1connect.KVClient
	Episodic episodicv1connect.EpisodicClient
}

// New returns a Client for the mindD gRPC endpoint, such as
// "http://mind:7777". An http endpoint is spoken to as unencrypted HTTP/2,
// which sends the token in clear text, so use it only on a private network.
// It does not connect until the first call.
func New(endpoint string, token TokenSource) (*Client, error) {
	u, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, errors.New("memory: a token source is required")
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("memory: unexpected default transport")
	}
	transport = transport.Clone()
	protocols := new(http.Protocols)
	if u.Scheme == "http" {
		protocols.SetUnencryptedHTTP2(true)
		// A proxy would see the token, and cannot be assumed to speak h2c.
		transport.Proxy = nil
	} else {
		protocols.SetHTTP2(true)
	}
	transport.Protocols = protocols
	httpClient := &http.Client{
		Transport: transport,
		// A redirect could carry the token somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	opts := []connect.ClientOption{connect.WithGRPC(), connect.WithInterceptors(capability{token})}
	base := u.Scheme + "://" + u.Host
	return &Client{
		KV:       kvv1connect.NewKVClient(httpClient, base, opts...),
		Episodic: episodicv1connect.NewEpisodicClient(httpClient, base, opts...),
	}, nil
}

// ParseEndpoint checks that endpoint is an http or https URL naming only a
// host and optionally a port.
func ParseEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("memory: the endpoint must look like http://mind:7777")
	}
	return u, nil
}

type capability struct{ token TokenSource }

func (c capability) set(h http.Header) { h.Set(capabilityHeader, "Bearer "+c.token()) }

func (c capability) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		c.set(req.Header())
		return next(ctx, req)
	}
}

func (c capability) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		c.set(conn.RequestHeader())
		return conn
	}
}

func (c capability) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}
