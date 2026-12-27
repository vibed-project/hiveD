// Package memory is hiveD's use of mindD, its default memory service
// (ADR-0004): the client generated from mindD's vendored API
// (third_party/mindd), and the layout that says where a Run's memory lives and
// what its token allows.
package memory

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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
//
// trust, if given, says how to check mindD's certificate instead of with the
// system roots and the host name (see TLS).
func New(endpoint string, token TokenSource, trust ...TLS) (*Client, error) {
	u, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	var t TLS
	if len(trust) > 0 {
		t = trust[0]
	}
	tlsConfig, err := t.config(u)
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
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
	}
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

// TLS says how a Drone checks mindD's certificate. The zero value uses the
// system roots and the endpoint's host name, as any https client does.
type TLS struct {
	// CAPEM replaces the system roots with these PEM certificates.
	CAPEM string
	// ServerID, a SPIFFE ID such as spiffe://example.org/mindd, is checked
	// against the certificate's URI SAN instead of the host name: an
	// X.509-SVID names no host. The chain must still verify against CAPEM,
	// which it requires.
	ServerID string
}

func (t TLS) config(u *url.URL) (*tls.Config, error) {
	if t.CAPEM == "" && t.ServerID == "" {
		return nil, nil
	}
	if u.Scheme != "https" {
		return nil, errors.New("memory: a CA or a server ID needs an https endpoint")
	}
	if t.CAPEM == "" {
		return nil, errors.New("memory: a server ID needs the CA that signs it")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(t.CAPEM)) {
		return nil, errors.New("memory: the CA holds no PEM certificate")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if t.ServerID == "" {
		return cfg, nil
	}
	want, err := url.Parse(t.ServerID)
	if err != nil || want.Scheme != "spiffe" || want.Host == "" {
		return nil, fmt.Errorf("memory: server ID %q is not a SPIFFE ID", t.ServerID)
	}
	// The chain and the ID are checked below; Go's own check would want a
	// host name the SVID does not have. VerifyConnection runs on every
	// connection, resumed ones too.
	cfg.InsecureSkipVerify = true //nolint:gosec // verified by VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		certs := cs.PeerCertificates
		if len(certs) == 0 {
			return errors.New("memory: mindD sent no certificate")
		}
		inter := x509.NewCertPool()
		for _, c := range certs[1:] {
			inter.AddCert(c)
		}
		if _, err := certs[0].Verify(x509.VerifyOptions{
			Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			return fmt.Errorf("memory: mindD's certificate: %w", err)
		}
		if len(certs[0].URIs) != 1 || certs[0].URIs[0].String() != t.ServerID {
			return fmt.Errorf("memory: mindD's certificate is not for %s", t.ServerID)
		}
		return nil
	}
	return cfg, nil
}
