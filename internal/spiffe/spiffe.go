// Package spiffe gives the Keeper a SPIFFE workload identity, as an option
// (hiveD#75, vibeD ADR-0003 A.2). The Keeper takes its X.509-SVID and trust
// bundle from the SPIFFE Workload API, rotating them as they arrive, and its
// outbound clients (the Tool Broker, the Model Gateway and the vibeD
// Executor) call the endpoints the configuration lists over mTLS, admitting
// only servers whose SPIFFE ID the configuration allows for that endpoint.
//
// Cells never get an SVID: the agent's code could read it. They keep their
// Run tokens, and the Keeper's components present the SVID for them.
package spiffe

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	"sigs.k8s.io/yaml"
)

// Config turns SPIFFE on. The zero value is off.
type Config struct {
	// TrustDomain is the trust domain, such as example.org.
	TrustDomain string
	// Socket is the Workload API address, such as
	// unix:///run/spire/agent/public/api.sock. Empty means the
	// SPIFFE_ENDPOINT_SOCKET environment variable.
	Socket string
	// ID is the SPIFFE ID the Keeper's SVID must have. Empty means
	// spiffe://<trust-domain>/hived/<hive>/keeper.
	ID string
	// Peers says which endpoints are called over mTLS and which servers
	// they may be.
	Peers []Peer
}

// Peer is one rule: requests to Endpoints go over mTLS, and the server must
// present an SVID whose ID matches one of IDs. In an ID, "*" matches one
// path segment, as in spiffe://example.org/steward/*.
type Peer struct {
	Endpoints []string `json:"endpoints"`
	IDs       []string `json:"ids"`
}

// Enabled reports whether SPIFFE is configured.
func (c Config) Enabled() bool { return c.TrustDomain != "" }

// KeeperID is the suggested SPIFFE ID of a hive's Keeper.
func KeeperID(td spiffeid.TrustDomain, hive string) (spiffeid.ID, error) {
	return spiffeid.FromSegments(td, "hived", hive, "keeper")
}

// LoadPeers reads the peers file: YAML or JSON with a list "peers".
func LoadPeers(file string) ([]Peer, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the operator's own configuration file
	if err != nil {
		return nil, fmt.Errorf("spiffe: read peers file: %w", err)
	}
	var doc struct {
		Peers []Peer `json:"peers"`
	}
	if err := yaml.UnmarshalStrict(b, &doc); err != nil {
		return nil, fmt.Errorf("spiffe: peers file %s: %w", file, err)
	}
	return doc.Peers, nil
}

// source is what the Workload API client gives: the current SVID and bundle.
type source interface {
	x509svid.Source
	x509bundle.Source
}

// Identity is the Keeper's SVID and the rules for calling peers with it.
type Identity struct {
	id    spiffeid.ID
	td    spiffeid.TrustDomain
	src   source
	close func() error
	peers []peer
}

type peer struct {
	endpoints []*url.URL
	ids       []string
	transport *http.Transport
}

// startTimeout bounds how long Start waits for the first SVID.
const startTimeout = 30 * time.Second

// Start connects to the Workload API, waits for the first SVID and checks
// that it is the Keeper's. The Identity keeps following the Workload API
// until Close.
func Start(ctx context.Context, cfg Config, hive string) (*Identity, error) {
	var opts []workloadapi.X509SourceOption
	if cfg.Socket != "" {
		opts = append(opts, workloadapi.WithClientOptions(workloadapi.WithAddr(cfg.Socket)))
	}
	sctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	src, err := workloadapi.NewX509Source(sctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("spiffe: no SVID from the Workload API: %w", err)
	}
	id, err := newIdentity(cfg, hive, src)
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	id.close = src.Close
	return id, nil
}

func newIdentity(cfg Config, hive string, src source) (*Identity, error) {
	td, err := spiffeid.TrustDomainFromString(cfg.TrustDomain)
	if err != nil {
		return nil, fmt.Errorf("spiffe: trust domain: %w", err)
	}
	want, err := KeeperID(td, hive)
	if err != nil {
		return nil, fmt.Errorf("spiffe: the Keeper's ID: %w", err)
	}
	if cfg.ID != "" {
		if want, err = spiffeid.FromString(cfg.ID); err != nil {
			return nil, fmt.Errorf("spiffe: ID: %w", err)
		}
		if !want.MemberOf(td) {
			return nil, fmt.Errorf("spiffe: ID %s is not in trust domain %s", want, td)
		}
	}
	svid, err := src.GetX509SVID()
	if err != nil {
		return nil, fmt.Errorf("spiffe: SVID: %w", err)
	}
	if svid.ID != want {
		return nil, fmt.Errorf("spiffe: the Workload API gave the SVID %s; the Keeper's is %s", svid.ID, want)
	}
	i := &Identity{id: want, td: td, src: src, close: func() error { return nil }}
	for n, p := range cfg.Peers {
		cp, err := i.compile(p)
		if err != nil {
			return nil, fmt.Errorf("spiffe: peer %d: %w", n+1, err)
		}
		i.peers = append(i.peers, cp)
	}
	return i, nil
}

func (i *Identity) compile(p Peer) (peer, error) {
	if len(p.Endpoints) == 0 || len(p.IDs) == 0 {
		return peer{}, errors.New("needs endpoints and ids")
	}
	var out peer
	for _, e := range p.Endpoints {
		u, err := url.Parse(e)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return peer{}, fmt.Errorf("endpoint %q must be an https URL with a host and no query", e)
		}
		out.endpoints = append(out.endpoints, u)
	}
	prefix := i.td.IDString() + "/"
	for _, id := range p.IDs {
		if !strings.HasPrefix(id, prefix) {
			return peer{}, fmt.Errorf("%q is not a SPIFFE ID in trust domain %s", id, i.td)
		}
		if _, err := path.Match(id, ""); err != nil {
			return peer{}, fmt.Errorf("%q: %w", id, err)
		}
	}
	out.ids = append([]string(nil), p.IDs...)
	tc := tlsconfig.MTLSClientConfig(i.src, i.src, tlsconfig.AdaptMatcher(matchAny(out.ids)))
	tc.MinVersion = tls.VersionTLS12
	out.transport = &http.Transport{
		TLSClientConfig:     tc,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		// A new handshake picks up a rotated SVID.
		IdleConnTimeout: 90 * time.Second,
	}
	return out, nil
}

// matchAny admits a server whose ID matches one of the patterns.
func matchAny(patterns []string) func(spiffeid.ID) error {
	return func(id spiffeid.ID) error {
		for _, p := range patterns {
			if ok, _ := path.Match(p, id.String()); ok {
				return nil
			}
		}
		return fmt.Errorf("spiffe: server %s is not allowed for this endpoint", id)
	}
}

// ID is the Keeper's SPIFFE ID.
func (i *Identity) ID() spiffeid.ID { return i.id }

// Close stops following the Workload API.
func (i *Identity) Close() error { return i.close() }

// Covers reports whether requests to endpoint go over mTLS.
func (i *Identity) Covers(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	_, ok := i.peerFor(u)
	return ok
}

func (i *Identity) peerFor(u *url.URL) (*peer, bool) {
	for n := range i.peers {
		for _, e := range i.peers[n].endpoints {
			if inside(e, u) {
				return &i.peers[n], true
			}
		}
	}
	// The same host and port over plain http would bypass the rule.
	if u.Scheme == "http" {
		https := *u
		https.Scheme = "https"
		for n := range i.peers {
			for _, e := range i.peers[n].endpoints {
				if strings.EqualFold(e.Host, https.Host) {
					return &i.peers[n], true
				}
			}
		}
	}
	return nil, false
}

// inside reports whether u is e or below it, the way the Tool Broker's
// allowlist matches.
func inside(e, u *url.URL) bool {
	if e.Scheme != u.Scheme || !strings.EqualFold(e.Host, u.Host) {
		return false
	}
	base := strings.TrimSuffix(e.EscapedPath(), "/")
	p := u.EscapedPath()
	if p != base && !strings.HasPrefix(p, base+"/") {
		return false
	}
	return !strings.Contains(p, "..") && !strings.Contains(strings.ToLower(p), "%2e")
}

// RoundTripper sends a request to an endpoint a Peer lists over mTLS with
// the Keeper's SVID, and every other request through next (nil means
// http.DefaultTransport). A request to a listed host over plain http is
// refused rather than sent without mTLS.
func (i *Identity) RoundTripper(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return roundTripper{i: i, next: next}
}

type roundTripper struct {
	i    *Identity
	next http.RoundTripper
}

func (rt roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	p, ok := rt.i.peerFor(req.URL)
	if !ok {
		return rt.next.RoundTrip(req)
	}
	if req.URL.Scheme != "https" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("spiffe: %s is called over mTLS; use https", req.URL.Host)
	}
	return p.transport.RoundTrip(req)
}

// CloseIdleConnections closes the mTLS connections and next's.
func (rt roundTripper) CloseIdleConnections() {
	for n := range rt.i.peers {
		rt.i.peers[n].transport.CloseIdleConnections()
	}
	if c, ok := rt.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// BundlePEM is the current X.509 trust bundle, as PEM, for the trust domain
// of the SPIFFE ID peer: what a Cell needs to check that peer's SVID. It
// holds public certificates only.
func (i *Identity) BundlePEM(peer string) (string, error) {
	id, err := spiffeid.FromString(peer)
	if err != nil {
		return "", fmt.Errorf("spiffe: %w", err)
	}
	b, err := i.src.GetX509BundleForTrustDomain(id.TrustDomain())
	if err != nil {
		return "", fmt.Errorf("spiffe: no bundle for %s: %w", id.TrustDomain(), err)
	}
	var out []byte
	for _, c := range b.X509Authorities() {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("spiffe: the bundle for %s is empty", id.TrustDomain())
	}
	return string(out), nil
}
