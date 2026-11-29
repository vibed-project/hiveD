package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/identity"
)

func TestPlanScheduling(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "k")
	if err := identity.GenerateSigningKey().WriteFile(keyFile); err != nil {
		t.Fatal(err)
	}
	valid := config.Config{
		HiveName: "h", SigningKeyFile: keyFile, Executor: "local-docker", EngineSocket: "/run/engine.sock",
		KeeperContainer: "hive-keeper-1", CellKeeperURL: "http://keeper:8080",
	}
	change := func(f func(*config.Config)) config.Config {
		c := valid
		f(&c)
		return c
	}
	for _, tc := range []struct {
		name    string
		cfg     config.Config
		wantErr string
		wantOff bool
	}{
		{name: "off by default", cfg: config.Config{HiveName: "h"}, wantOff: true},
		{name: "off with dev auth", cfg: config.Config{HiveName: "h", InsecureDevAuth: true}, wantOff: true},
		{name: "valid", cfg: valid},
		{name: "unknown executor", cfg: change(func(c *config.Config) { c.Executor = "fake" }), wantErr: "unknown executor"},
		{name: "dev auth", cfg: change(func(c *config.Config) { c.InsecureDevAuth = true }), wantErr: "full access"},
		{name: "no signing key", cfg: change(func(c *config.Config) { c.SigningKeyFile = "" }), wantErr: "SIGNING_KEY"},
		{name: "bad key file", cfg: change(func(c *config.Config) { c.SigningKeyFile = keyFile + ".none" }), wantErr: "signing key"},
		{name: "no keeper container", cfg: change(func(c *config.Config) { c.KeeperContainer = "" }), wantErr: "KEEPER_CONTAINER"},
		{name: "no URL", cfg: change(func(c *config.Config) { c.CellKeeperURL = "" }), wantErr: "CELL_KEEPER_URL"},
		{name: "URL without scheme", cfg: change(func(c *config.Config) { c.CellKeeperURL = "keeper:8080" }), wantErr: "CELL_KEEPER_URL"},
		{name: "URL with path", cfg: change(func(c *config.Config) { c.CellKeeperURL = "http://keeper:8080/api" }), wantErr: "CELL_KEEPER_URL"},
		{name: "URL with credentials", cfg: change(func(c *config.Config) { c.CellKeeperURL = "http://a:b@keeper" }), wantErr: "CELL_KEEPER_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planScheduling(tc.cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (plan == nil) != tc.wantOff {
				t.Fatalf("plan = %+v, want off = %v", plan, tc.wantOff)
			}
			if plan != nil {
				p := plan.engine.Peers
				if len(p) != 1 || p[0].Container != "hive-keeper-1" || p[0].Alias != "keeper" ||
					plan.engine.AllowHostAccess || plan.engine.HiveName != "h" || plan.engine.Socket != "/run/engine.sock" {
					t.Fatalf("engine = %+v", plan.engine)
				}
			}
		})
	}
}

func TestPlanMemory(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) (string, identity.PublicKey) {
		k := identity.GenerateSigningKey()
		path := filepath.Join(dir, name)
		if err := k.WriteFile(path); err != nil {
			t.Fatal(err)
		}
		return path, k.Public()
	}
	keeperKey, _ := write("keeper")
	mindKey, _ := write("mind")
	oldKey, oldPublic := write("old")
	trusted := filepath.Join(dir, "trusted")
	if err := os.WriteFile(trusted, []byte(oldPublic.Hex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := config.Config{
		HiveName: "h", SigningKeyFile: keeperKey, TrustedKeysFile: trusted, Executor: "local-docker",
		KeeperContainer: "keeper-1", CellKeeperURL: "http://keeper:8080",
		MindEndpoint: "http://mind:7777", MindSigningKeyFile: mindKey, MindContainer: "mind-1",
	}
	change := func(f func(*config.Config)) config.Config {
		c := valid
		f(&c)
		return c
	}
	for _, tc := range []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{name: "valid", cfg: valid},
		{name: "no endpoint", cfg: change(func(c *config.Config) { c.MindEndpoint = "" }), wantErr: "needs all of"},
		{name: "no key", cfg: change(func(c *config.Config) { c.MindSigningKeyFile = "" }), wantErr: "needs all of"},
		{name: "no container", cfg: change(func(c *config.Config) { c.MindContainer = "" }), wantErr: "needs all of"},
		{name: "only a namespace", cfg: change(func(c *config.Config) {
			c.MindEndpoint, c.MindSigningKeyFile, c.MindContainer, c.MindKVNamespace = "", "", "", "x"
		}), wantErr: "needs all of"},
		{name: "bad endpoint", cfg: change(func(c *config.Config) { c.MindEndpoint = "mind:7777" }), wantErr: "endpoint"},
		{name: "wildcard namespace", cfg: change(func(c *config.Config) { c.MindEpisodicNamespace = "*" }), wantErr: "namespace"},
		{name: "keeper's own key", cfg: change(func(c *config.Config) { c.MindSigningKeyFile = keeperKey }), wantErr: "different key"},
		{name: "a trusted old key", cfg: change(func(c *config.Config) { c.MindSigningKeyFile = oldKey }), wantErr: "different key"},
		{name: "same host name", cfg: change(func(c *config.Config) { c.MindEndpoint = "http://keeper:7777" }), wantErr: "different host names"},
		{name: "without an executor", cfg: change(func(c *config.Config) { c.Executor = "" }), wantErr: "without HIVED_EXECUTOR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planScheduling(tc.cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p := plan.engine.Peers
			if plan.memory == nil || len(p) != 2 || p[1].Container != "mind-1" || p[1].Alias != "mind" {
				t.Fatalf("memory %v, peers %+v", plan.memory, p)
			}
		})
	}
}

func TestHostAccessIsOffByDefault(t *testing.T) {
	for _, k := range []string{"HIVED_ENGINE_ALLOW_HOST_ACCESS", "HIVED_EXECUTOR"} {
		t.Setenv(k, "")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineAllowHostAccess || cfg.Executor != "" {
		t.Fatalf("executor %q, host access %v: both must be off by default", cfg.Executor, cfg.EngineAllowHostAccess)
	}
}
