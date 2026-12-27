package mcpclient

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"

	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/spiffe"
	"github.com/vibed-project/hiveD/internal/spiffe/spiffetest"
)

var keeperID = spiffeid.RequireFromString("spiffe://example.org/hived/h/keeper")

// mtlsFakeServer serves the fake MCP server over mTLS with an SVID for path,
// admitting only the Keeper, and records the client's SPIFFE ID.
func mtlsFakeServer(t *testing.T, ca *spiffetest.CA, path string) (*fakeServer, string, *spiffeid.ID) {
	t.Helper()
	f := &fakeServer{onCall: answer}
	var client spiffeid.ID
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if id, err := x509svid.IDFromCert(r.TLS.PeerCertificates[0]); err == nil {
			client = id
		}
		f.serve(w, r)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(tls.NewListener(ln, ca.ServerTLS(ca.SVID(t, path), keeperID))) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f, "https://" + ln.Addr().String() + "/mcp", &client
}

// TestAToolServerIsCalledWithTheKeepersSVID is hiveD#75's: with SPIFFE on,
// the Tool Broker's client reaches a tool server over mTLS with the
// Keeper's SVID, and refuses a server the configuration does not allow.
func TestAToolServerIsCalledWithTheKeepersSVID(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/h/keeper"), ca.Bundle())
	good, goodURL, client := mtlsFakeServer(t, ca, "/tools/hello")
	_, evilURL, _ := mtlsFakeServer(t, ca, "/tools/evil")

	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := spiffe.Start(sctx, spiffe.Config{TrustDomain: "example.org", Socket: w.Addr, Peers: []spiffe.Peer{
		{Endpoints: []string{goodURL}, IDs: []string{"spiffe://example.org/tools/hello"}},
		{Endpoints: []string{evilURL}, IDs: []string{"spiffe://example.org/tools/hello"}},
	}}, "h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = id.Close() })
	c := New("test").WrapTransport(id.RoundTripper)

	tools, err := c.ListTools(ctx(t), broker.Target{Endpoint: goodURL})
	if err != nil || len(tools) != 1 {
		t.Fatalf("ListTools over mTLS = %+v, %v", tools, err)
	}
	res, err := c.CallTool(ctx(t), broker.Target{Endpoint: goodURL}, "echo", map[string]any{"text": "hi"})
	if err != nil || res.IsError || good.calls.Load() != 1 {
		t.Fatalf("CallTool over mTLS = %+v, %v", res, err)
	}
	if *client != keeperID {
		t.Fatalf("the server saw %q, want the Keeper's SVID", client)
	}

	if _, err := c.ListTools(ctx(t), broker.Target{Endpoint: evilURL}); err == nil {
		t.Fatal("a server with an ID the configuration does not allow was listed")
	}
	// Without SPIFFE, the same client cannot reach an mTLS server at all.
	if _, err := New("test").ListTools(ctx(t), broker.Target{Endpoint: goodURL}); err == nil {
		t.Fatal("reached an mTLS server without an SVID")
	}
}
