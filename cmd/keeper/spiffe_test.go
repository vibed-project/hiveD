package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/spiffe"
	"github.com/vibed-project/hiveD/internal/spiffe/spiffetest"
	"github.com/vibed-project/hiveD/internal/store"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestSPIFFEIsOffByDefault(t *testing.T) {
	for _, k := range []string{"HIVED_SPIFFE_TRUST_DOMAIN", "HIVED_SPIFFE_SOCKET", "HIVED_SPIFFE_ID", "HIVED_SPIFFE_PEERS_FILE"} {
		t.Setenv(k, "")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	id, err := startSPIFFE(context.Background(), cfg, discard)
	if err != nil || id != nil {
		t.Fatalf("startSPIFFE = %v, %v; want nothing", id, err)
	}
	// Without SPIFFE the plan's clients are left as they are.
	p := &schedulingPlan{executor: executorVibed}
	if p.vibed.HTTPClient != nil || p.spiffe != nil {
		t.Fatal("the plan was changed")
	}
	t.Setenv("HIVED_SPIFFE_PEERS_FILE", "/x")
	if _, err := config.FromEnv(); err == nil {
		t.Fatal("a peers file without a trust domain was accepted")
	}
}

func TestUseSPIFFEWrapsTheKeepersClients(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/h/keeper"), ca.Bundle())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := startSPIFFE(ctx, config.Config{HiveName: "h", SPIFFETrustDomain: "example.org", SPIFFESocket: w.Addr}, discard)
	if err != nil || id == nil {
		t.Fatalf("startSPIFFE = %v, %v", id, err)
	}
	t.Cleanup(func() { _ = id.Close() })

	prov, err := gateway.NewOpenAI("https://routed.example.org/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	p := &schedulingPlan{executor: executorVibed, models: &modelPlan{config: gateway.Config{Providers: map[string]gateway.Provider{"routed": prov}}}}
	p.useSPIFFE(id)
	if p.spiffe != id || p.vibed.HTTPClient == nil || p.vibed.HTTPClient.Transport == nil {
		t.Fatalf("the vibeD Executor's client was not wrapped: %+v", p.vibed.HTTPClient)
	}
	if p.mcpClient() == nil {
		t.Fatal("no MCP client")
	}
}

func TestSPIFFEStartFailsOnTheWrongSVID(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/other-hive/keeper"), ca.Bundle())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if id, err := startSPIFFE(ctx, config.Config{HiveName: "h", SPIFFETrustDomain: "example.org", SPIFFESocket: w.Addr}, discard); err == nil {
		_ = id.Close()
		t.Fatal("started with another hive's SVID")
	}
}

func TestTheBundleIsServed(t *testing.T) {
	key := identity.GenerateSigningKey()
	v, err := identity.NewTokenVerifier("h", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	get := func(t *testing.T, opts ...api.Option) *http.Response {
		t.Helper()
		srv := httptest.NewServer(api.NewHandler(store.NewMemoryStore(), store.NewMemoryStore(), v, discard, nil, opts...))
		t.Cleanup(srv.Close)
		res, err := srv.Client().Get(srv.URL + spiffe.BundlePath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res
	}

	res := get(t, spiffeBundle(v, time.Unix(1700000000, 0)))
	var doc struct {
		Keys []map[string]string `json:"keys"`
		Seq  uint64              `json:"spiffe_sequence"`
	}
	if err := json.NewDecoder(res.Body).Decode(&doc); err != nil || len(doc.Keys) != 1 || doc.Keys[0]["kid"] != key.Public().ID ||
		doc.Keys[0]["use"] != "jwt-svid" || doc.Seq != 1700000000 {
		t.Fatalf("bundle = %+v, %v", doc, err)
	}
	if res := get(t); res.StatusCode != http.StatusNotFound {
		t.Fatalf("bundle without SPIFFE: %s", res.Status)
	}
}

// TestCellsGetTheKeepersBundleForMindD: with HIVED_MIND_SERVER_ID and no
// CA file, Cells check mindD's SVID against the Keeper's own bundle.
func TestCellsGetTheKeepersBundleForMindD(t *testing.T) {
	ca := spiffetest.NewCA(t, "example.org")
	w := spiffetest.StartWorkloadAPI(t, ca.SVID(t, "/hived/h/keeper"), ca.Bundle())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := startSPIFFE(ctx, config.Config{HiveName: "h", SPIFFETrustDomain: "example.org", SPIFFESocket: w.Addr}, discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = id.Close() })
	p := &schedulingPlan{memory: &memoryPlan{layout: memory.Layout{Endpoint: "https://mind:7778", ServerID: "spiffe://example.org/mindd"}}}
	p.useSPIFFE(id)
	if p.memory.layout.CA == nil {
		t.Fatal("no CA for Cells")
	}
	got, err := p.memory.layout.CA()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(got))
	if block == nil || !bytes.Equal(block.Bytes, ca.Bundle().X509Authorities()[0].Raw) {
		t.Fatalf("CA = %q", got)
	}
	// A CA file the operator set wins, and without a server ID nothing is set.
	set := func() (string, error) { return "file", nil }
	q := &schedulingPlan{memory: &memoryPlan{layout: memory.Layout{ServerID: "spiffe://example.org/mindd", CA: set}}}
	q.useSPIFFE(id)
	if pem, _ := q.memory.layout.CA(); pem != "file" {
		t.Fatalf("CA = %q", pem)
	}
	r := &schedulingPlan{memory: &memoryPlan{layout: memory.Layout{Endpoint: "http://mind:7777"}}}
	r.useSPIFFE(id)
	if r.memory.layout.CA != nil {
		t.Fatal("a CA without a server ID")
	}
}

// testCAPEM is a PEM CA certificate for config tests.
func testCAPEM(t *testing.T) string {
	t.Helper()
	ca := spiffetest.NewCA(t, "example.org")
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Bundle().X509Authorities()[0].Raw}))
}
