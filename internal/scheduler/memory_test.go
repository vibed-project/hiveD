package scheduler_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
)

type fakeMemoryIssuer struct {
	mu     sync.Mutex
	grants []identity.MemoryGrant
	err    error
}

func (f *fakeMemoryIssuer) Issue(g identity.MemoryGrant) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	f.grants = append(f.grants, g)
	return fmt.Sprintf("mind-token-%d", len(f.grants)), nil
}

func TestDroneGetsItsMemory(t *testing.T) {
	h, d := started(t)
	layout, err := memory.NewLayout("http://mind:7777", "", "")
	if err != nil {
		t.Fatal(err)
	}
	issuer := &fakeMemoryIssuer{err: errBoom}
	h.drones.WithMemory(issuer, layout)

	// A token that cannot be issued must not cost the attempt its one
	// bootstrap.
	if _, err := d.bootstrap(); err == nil {
		t.Fatal("bootstrap succeeded without a memory token")
	}
	h.expect("r1", scheduling, 1)
	issuer.err = nil

	boot := d.mustBootstrap()
	uid := h.run("r1").Resource.UID
	m := boot.Manifest.Memory
	if boot.MemoryToken != "mind-token-1" || m.GetEndpoint() != "http://mind:7777" ||
		m.GetKeyPrefix() != "run/"+uid+"/" || m.GetSessionId() != "run/"+uid {
		t.Fatalf("token %q, memory %v", boot.MemoryToken, m)
	}
	g := issuer.grants[0]
	if g.Tenant != "acme" || g.Agent != "bot" || g.TTL != time.Hour || len(g.Namespaces) != 2 || len(g.Ops) != 4 {
		t.Fatalf("grant = %+v", g)
	}

	if resp := d.mustHeartbeat(1, ""); resp.MemoryToken != "" || len(issuer.grants) != 1 {
		t.Fatalf("a memory token was refreshed early: %q", resp.MemoryToken)
	}
	h.clock.advance(31 * time.Minute)
	resp := d.mustHeartbeat(2, "")
	if resp.IdentityToken == "" || resp.MemoryToken != "mind-token-2" {
		t.Fatalf("refresh: identity %t, memory %q", resp.IdentityToken != "", resp.MemoryToken)
	}
}

func TestWithoutMemoryTheDroneGetsNone(t *testing.T) {
	h, d := started(t)
	boot := d.mustBootstrap()
	if boot.MemoryToken != "" || boot.Manifest.Memory != nil {
		t.Fatalf("token %q, memory %v", boot.MemoryToken, boot.Manifest.Memory)
	}
	h.clock.advance(31 * time.Minute)
	if resp := d.mustHeartbeat(1, ""); resp.MemoryToken != "" {
		t.Fatalf("memory token = %q", resp.MemoryToken)
	}
}

// TestDroneGetsMindDsCA: a Cell gets the CA and SPIFFE ID it checks mindD
// with, and a CA that cannot be read does not cost the attempt its one
// bootstrap.
func TestDroneGetsMindDsCA(t *testing.T) {
	h, d := started(t)
	layout, err := memory.NewLayout("https://mind:7778", "", "")
	if err != nil {
		t.Fatal(err)
	}
	ca := "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n"
	readErr := errBoom
	layout.ServerID = "spiffe://example.org/mindd"
	layout.CA = func() (string, error) { return ca, readErr }
	h.drones.WithMemory(&fakeMemoryIssuer{}, layout)

	if _, err := d.bootstrap(); err == nil {
		t.Fatal("bootstrap succeeded without mindD's CA")
	}
	h.expect("r1", scheduling, 1)
	readErr = nil
	m := d.mustBootstrap().Manifest.Memory
	if m.GetCaPem() != ca || m.GetServerId() != "spiffe://example.org/mindd" {
		t.Fatalf("memory = %v", m)
	}
}
