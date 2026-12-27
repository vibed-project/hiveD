package memory_test

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kvv1 "github.com/vibed-project/hiveD/gen/mindd/kv/v1"
	"github.com/vibed-project/hiveD/gen/mindd/kv/v1/kvv1connect"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/spiffe/spiffetest"
)

// svidMind is a mindD on its token-only port: TLS with its X.509-SVID,
// which names no host, and no client certificate asked for.
func svidMind(t *testing.T, ca *spiffetest.CA, path string) string {
	t.Helper()
	svid := ca.SVID(t, path)
	cert := tls.Certificate{PrivateKey: svid.PrivateKey}
	for _, c := range svid.Certificates {
		cert.Certificate = append(cert.Certificate, c.Raw)
	}
	mux := http.NewServeMux()
	mux.Handle(kvv1connect.NewKVHandler(fakeKV{}))
	srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}} //nolint:gosec // test server
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String()
}

func bundlePEM(ca *spiffetest.CA) string {
	var out []byte
	for _, c := range ca.Bundle().X509Authorities() {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return string(out)
}

func get(t *testing.T, endpoint string, trust memory.TLS) error {
	t.Helper()
	c, err := memory.New(endpoint, func() string { return "tok" }, trust)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.KV.Get(context.Background(), connect.NewRequest(&kvv1.GetRequest{Namespace: "n", Key: "k"}))
	return err
}

// TestADroneChecksMindDsSPIFFEID: with mindD's trust bundle and SPIFFE ID, a
// Drone reaches mindD's token-only port although its SVID names no host, and
// refuses any other server.
func TestADroneChecksMindDsSPIFFEID(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	mind := svidMind(t, ca, "/mindd")
	const id = "spiffe://example.org/mindd"

	if err := get(t, mind, memory.TLS{CAPEM: bundlePEM(ca), ServerID: id}); err != nil {
		t.Fatalf("the right mindD: %v", err)
	}
	other := spiffetest.NewCA(t, "example.org")
	for name, trust := range map[string]memory.TLS{
		"another ID":       {CAPEM: bundlePEM(ca), ServerID: "spiffe://example.org/impostor"},
		"another CA":       {CAPEM: bundlePEM(other), ServerID: id},
		"the system roots": {},
		"a CA but no ID":   {CAPEM: bundlePEM(ca)}, // checks a host name the SVID lacks
	} {
		t.Run(name, func(t *testing.T) {
			if err := get(t, mind, trust); err == nil {
				t.Fatal("connected")
			}
		})
	}
	// A server with an SVID for another path of the same trust domain.
	impostor := svidMind(t, ca, "/not-mindd")
	if err := get(t, impostor, memory.TLS{CAPEM: bundlePEM(ca), ServerID: id}); err == nil || !strings.Contains(err.Error(), "not for") {
		t.Fatalf("impostor: %v", err)
	}
}

func TestTLSConfigErrors(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	for name, tc := range map[string]struct {
		endpoint string
		trust    memory.TLS
	}{
		"an ID without a CA":   {"https://mind:7778", memory.TLS{ServerID: "spiffe://example.org/mindd"}},
		"a CA over plain http": {"http://mind:7777", memory.TLS{CAPEM: bundlePEM(ca)}},
		"no PEM":               {"https://mind:7778", memory.TLS{CAPEM: "nope"}},
		"not a SPIFFE ID":      {"https://mind:7778", memory.TLS{CAPEM: bundlePEM(ca), ServerID: "https://mind"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := memory.New(tc.endpoint, func() string { return "" }, tc.trust); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
