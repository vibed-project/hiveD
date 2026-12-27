package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/config"
)

// TestNoPDPByDefault: without HIVED_PDP_URL the Broker and the Gateway get
// no Authorizer, so they decide with Policies alone (authz.Local) and make
// no authorization call over the network.
func TestNoPDPByDefault(t *testing.T) {
	for _, k := range []string{"HIVED_PDP_URL", "HIVED_PDP_NAME", "HIVED_PDP_TOKEN_FILE", "HIVED_PDP_TIMEOUT", "HIVED_PDP_CACHE_TTL"} {
		t.Setenv(k, "")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	az, err := newAuthorizer(cfg, nil, discard)
	if err != nil || az != nil {
		t.Fatalf("authorizer = %v, %v; want none", az, err)
	}
	p := &schedulingPlan{}
	if p.authorizer != nil {
		t.Fatal("a plan has an authorizer by default")
	}
}

func TestNewAuthorizer(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	az, err := newAuthorizer(config.Config{PDPURL: "https://pdp.example.org", PDPName: "central", PDPTokenFile: token, PDPTimeout: time.Second}, nil, discard)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := az.(*authz.Narrowed); !ok || n.By() != "pdp:central" {
		t.Fatalf("authorizer = %#v", az)
	}
	for name, cfg := range map[string]config.Config{
		"a missing token file":    {PDPURL: "https://pdp.example.org", PDPTokenFile: filepath.Join(dir, "none")},
		"an empty token file":     {PDPURL: "https://pdp.example.org", PDPTokenFile: empty},
		"a bad URL":               {PDPURL: "pdp.example.org"},
		"a token over plain http": {PDPURL: "http://pdp.example.org", PDPTokenFile: token},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := newAuthorizer(cfg, nil, discard); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
