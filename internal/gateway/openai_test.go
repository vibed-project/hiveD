package gateway_test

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

	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/spiffe"
	"github.com/vibed-project/hiveD/internal/spiffe/spiffetest"
)

// TestAProviderIsCalledWithTheKeepersSVID is hiveD#75's for the Model
// Gateway: a provider endpoint listed as a SPIFFE peer, such as routeD, is
// called over mTLS with the Keeper's SVID.
func TestAProviderIsCalledWithTheKeepersSVID(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	keeper := spiffeid.RequireFromString("spiffe://example.org/hived/h/keeper")
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/h/keeper"), ca.Bundle())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		})}
	go func() { _ = srv.Serve(tls.NewListener(ln, ca.ServerTLS(ca.SVID(t, "/routed/main"), keeper))) }()
	t.Cleanup(func() { _ = srv.Close() })
	url := "https://" + ln.Addr().String() + "/v1"

	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := spiffe.Start(sctx, spiffe.Config{TrustDomain: "example.org", Socket: w.Addr, Peers: []spiffe.Peer{
		{Endpoints: []string{url}, IDs: []string{"spiffe://example.org/routed/*"}},
	}}, "h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = id.Close() })

	p, err := gateway.NewOpenAI(url, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Complete(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("reached an mTLS provider without an SVID")
	}
	p.WrapTransport(id.RoundTripper)
	got, err := p.Complete(context.Background(), []byte(`{}`))
	if err != nil || got.Usage == nil || got.Usage.Total != 2 {
		t.Fatalf("Complete over mTLS = %+v, %v", got, err)
	}
}
