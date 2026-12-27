package spiffe_test

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/bundle/spiffebundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"

	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/spiffe"
	"github.com/vibed-project/hiveD/internal/spiffe/spiffetest"
)

const (
	td   = "example.org"
	hive = "acceptance"
)

var keeperID = spiffeid.RequireFromString("spiffe://example.org/hived/acceptance/keeper")

// peerServer is an mTLS server that admits only the Keeper and records the
// serial of each client certificate it sees.
type peerServer struct {
	URL     string
	mu      sync.Mutex
	serials []string
	hits    int
}

func startPeer(t *testing.T, ca *spiffetest.CA, path string) *peerServer {
	t.Helper()
	p := &peerServer{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.hits++
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			id, err := x509svid.IDFromCert(r.TLS.PeerCertificates[0])
			if err != nil || id != keeperID {
				http.Error(w, "not the Keeper", http.StatusForbidden)
				return
			}
			p.serials = append(p.serials, r.TLS.PeerCertificates[0].SerialNumber.String())
		}
		_, _ = w.Write([]byte("hello " + r.URL.Path))
	})
	// Not httptest's TLS server: it adds a certificate of its own, which a
	// client sending no SNI would get instead of the SVID.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(tls.NewListener(ln, ca.ServerTLS(ca.SVID(t, path), keeperID))) }()
	t.Cleanup(func() { _ = srv.Close() })
	p.URL = "https://" + ln.Addr().String()
	return p
}

func (p *peerServer) lastSerial() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.serials) == 0 {
		return ""
	}
	return p.serials[len(p.serials)-1]
}

func start(t *testing.T, cfg spiffe.Config, w *spiffetest.WorkloadAPI) *spiffe.Identity {
	t.Helper()
	cfg.TrustDomain, cfg.Socket = td, w.Addr
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := spiffe.Start(ctx, cfg, hive)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = id.Close() })
	return id
}

func get(t *testing.T, rt http.RoundTripper, url string) (string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	var b strings.Builder
	buf := make([]byte, 512)
	n, _ := res.Body.Read(buf)
	b.Write(buf[:n])
	if res.StatusCode != http.StatusOK {
		return b.String(), &statusError{res.Status}
	}
	return b.String(), nil
}

type statusError struct{ s string }

func (e *statusError) Error() string { return e.s }

func TestStartTakesTheKeepersSVID(t *testing.T) {
	ca := spiffetest.NewCA(t, td)
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/acceptance/keeper"), ca.Bundle())
	if id := start(t, spiffe.Config{}, w); id.ID() != keeperID {
		t.Fatalf("ID = %s", id.ID())
	}
	other := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/ops/keeper"), ca.Bundle())
	if id := start(t, spiffe.Config{ID: "spiffe://example.org/hived/ops/keeper"}, other); id.ID().Path() != "/hived/ops/keeper" {
		t.Fatalf("ID = %s", id.ID())
	}
}

func TestStartRefuses(t *testing.T) {
	ca := spiffetest.NewCA(t, td)
	keeper := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/acceptance/keeper"), ca.Bundle())
	someoneElse := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/mindd/main"), ca.Bundle())
	for name, tc := range map[string]struct {
		cfg spiffe.Config
		w   *spiffetest.WorkloadAPI
	}{
		"another workload's SVID":  {spiffe.Config{}, someoneElse},
		"an ID in another domain":  {spiffe.Config{ID: "spiffe://other.org/hived/acceptance/keeper"}, keeper},
		"an http peer":             {spiffe.Config{Peers: []spiffe.Peer{{Endpoints: []string{"http://mind:7777"}, IDs: []string{"spiffe://example.org/mindd/*"}}}}, keeper},
		"a peer in another domain": {spiffe.Config{Peers: []spiffe.Peer{{Endpoints: []string{"https://mind:7777"}, IDs: []string{"spiffe://other.org/mindd/*"}}}}, keeper},
		"a bad pattern":            {spiffe.Config{Peers: []spiffe.Peer{{Endpoints: []string{"https://mind:7777"}, IDs: []string{"spiffe://example.org/mindd/["}}}}, keeper},
		"a peer without IDs":       {spiffe.Config{Peers: []spiffe.Peer{{Endpoints: []string{"https://mind:7777"}}}}, keeper},
		"a peer with a query":      {spiffe.Config{Peers: []spiffe.Peer{{Endpoints: []string{"https://mind:7777/?x=1"}, IDs: []string{"spiffe://example.org/mindd/*"}}}}, keeper},
	} {
		t.Run(name, func(t *testing.T) {
			tc.cfg.TrustDomain, tc.cfg.Socket = td, tc.w.Addr
			if id, err := spiffe.Start(context.Background(), tc.cfg, hive); err == nil {
				_ = id.Close()
				t.Fatal("started")
			}
		})
	}
}

func TestStartFailsWithoutAWorkloadAPI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cfg := spiffe.Config{TrustDomain: td, Socket: "unix://" + filepath.Join(t.TempDir(), "none.sock")}
	if id, err := spiffe.Start(ctx, cfg, hive); err == nil {
		_ = id.Close()
		t.Fatal("started without a Workload API")
	}
}

func TestPeersAreCalledOverMTLS(t *testing.T) {
	ca := spiffetest.NewCA(t, td)
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/acceptance/keeper"), ca.Bundle())
	steward := startPeer(t, ca, "/steward/main")
	impostor := startPeer(t, ca, "/tools/evil")
	foreign := startPeer(t, spiffetest.NewCA(t, "other.org"), "/steward/main")
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			t.Error("plain server got TLS")
		}
		_, _ = w.Write([]byte("plain"))
	}))
	t.Cleanup(plain.Close)

	id := start(t, spiffe.Config{Peers: []spiffe.Peer{
		{Endpoints: []string{steward.URL + "/mcp"}, IDs: []string{"spiffe://example.org/steward/*"}},
		{Endpoints: []string{impostor.URL}, IDs: []string{"spiffe://example.org/steward/*"}},
		{Endpoints: []string{foreign.URL}, IDs: []string{"spiffe://example.org/steward/*"}},
	}}, w)
	rt := id.RoundTripper(nil)

	if body, err := get(t, rt, steward.URL+"/mcp"); err != nil || body != "hello /mcp" {
		t.Fatalf("steward: %q, %v", body, err)
	}
	if steward.lastSerial() == "" {
		t.Fatal("steward saw no client SVID")
	}
	if _, err := get(t, rt, impostor.URL); err == nil {
		t.Fatal("a server with an ID the rule does not allow was called")
	}
	if _, err := get(t, rt, foreign.URL); err == nil {
		t.Fatal("a server from another trust domain was called")
	}
	steward.mu.Lock()
	before := steward.hits
	steward.mu.Unlock()
	if _, err := get(t, rt, strings.Replace(steward.URL, "https://", "http://", 1)+"/mcp"); err == nil || !strings.Contains(err.Error(), "use https") {
		t.Fatalf("plain http to a listed host: %v", err)
	}
	steward.mu.Lock()
	after := steward.hits
	steward.mu.Unlock()
	if after != before {
		t.Fatal("a plain http request reached the server")
	}
	// Outside the listed path, the same server is not a peer: the request
	// goes the default way, which does not trust its certificate.
	if !id.Covers(steward.URL+"/mcp/x") || id.Covers(steward.URL+"/other") {
		t.Fatal("Covers does not follow the endpoint's path")
	}
	if body, err := get(t, rt, plain.URL); err != nil || body != "plain" {
		t.Fatalf("an unlisted endpoint: %q, %v", body, err)
	}
}

func TestARotatedSVIDIsUsed(t *testing.T) {
	ca := spiffetest.NewCA(t, td)
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/acceptance/keeper"), ca.Bundle())
	steward := startPeer(t, ca, "/steward/main")
	id := start(t, spiffe.Config{Peers: []spiffe.Peer{{Endpoints: []string{steward.URL}, IDs: []string{"spiffe://example.org/steward/main"}}}}, w)
	rt := id.RoundTripper(nil)
	if _, err := get(t, rt, steward.URL); err != nil {
		t.Fatal(err)
	}
	first := steward.lastSerial()

	w.Set(t, ca.SVID(t, "/hived/acceptance/keeper"), ca.Bundle())
	deadline := time.Now().Add(5 * time.Second)
	for {
		rt.(interface{ CloseIdleConnections() }).CloseIdleConnections()
		if _, err := get(t, rt, steward.URL); err != nil {
			t.Fatal(err)
		}
		if steward.lastSerial() != first {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the rotated SVID was not used")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTheKeySetAsASPIFFEBundle(t *testing.T) {
	a, b := identity.GenerateSigningKey().Public(), identity.GenerateSigningKey().Public()
	doc, err := spiffe.Bundle([]identity.PublicKey{a, b}, 7)
	if err != nil {
		t.Fatal(err)
	}
	got, err := spiffebundle.Parse(spiffeid.RequireTrustDomainFromString(td), doc)
	if err != nil {
		t.Fatal(err)
	}
	if seq, ok := got.SequenceNumber(); !ok || seq != 7 {
		t.Fatalf("sequence = %d, %v", seq, ok)
	}
	if hint, ok := got.RefreshHint(); !ok || hint != spiffe.BundleRefreshHint {
		t.Fatalf("refresh hint = %s, %v", hint, ok)
	}
	auth := got.JWTAuthorities()
	if len(auth) != 2 || auth[a.ID] == nil || auth[b.ID] == nil {
		t.Fatalf("authorities = %v", auth)
	}
	if len(got.X509Authorities()) != 0 {
		t.Fatal("the bundle claims X.509 authorities")
	}
	if _, err := spiffe.Bundle([]identity.PublicKey{{ID: "k", Hex: "zz"}}, 1); err == nil {
		t.Fatal("a bad key was rendered")
	}
}

func TestLoadPeers(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "peers.yaml")
	if err := os.WriteFile(good, []byte("peers:\n  - endpoints: [\"https://steward:7476/mcp\"]\n    ids: [\"spiffe://example.org/steward/*\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	peers, err := spiffe.LoadPeers(good)
	if err != nil || len(peers) != 1 || peers[0].Endpoints[0] != "https://steward:7476/mcp" {
		t.Fatalf("peers = %+v, %v", peers, err)
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("peers:\n  - endpoint: https://x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := spiffe.LoadPeers(bad); err == nil {
		t.Fatal("an unknown field was accepted")
	}
	if _, err := spiffe.LoadPeers(filepath.Join(dir, "none.yaml")); err == nil {
		t.Fatal("a missing file was accepted")
	}
}
