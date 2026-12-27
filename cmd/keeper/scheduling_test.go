package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/executor"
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

func TestPlanVibed(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "k")
	mindKey := filepath.Join(dir, "mind")
	for _, f := range []string{keyFile, mindKey} {
		if err := identity.GenerateSigningKey().WriteFile(f); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("vibed-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	valid := config.Config{
		HiveName: "h", SigningKeyFile: keyFile, Executor: "vibed",
		VibedURL: "https://vibed.example", VibedTokenFile: tokenFile, VibedStopGrace: 30 * time.Second,
		CellKeeperURL: "http://hived-keeper.hived:8080",
		MindEndpoint:  "http://mind.hived.svc:7777", MindSigningKeyFile: mindKey,
	}
	change := func(f func(*config.Config)) config.Config {
		c := valid
		f(&c)
		return c
	}
	for _, tc := range []struct {
		name         string
		cfg          config.Config
		wantErr      string
		wantServices []string
	}{
		{name: "valid", cfg: valid, wantServices: []string{"hived/hived-keeper:8080", "hived/mind:7777"}},
		{name: "without memory", cfg: change(func(c *config.Config) { c.MindEndpoint, c.MindSigningKeyFile = "", "" }),
			wantServices: []string{"hived/hived-keeper:8080"}},
		{name: "no URL", cfg: change(func(c *config.Config) { c.VibedURL = "" }), wantErr: "HIVED_VIBED_URL"},
		{name: "keeper tokens and a token file", cfg: change(func(c *config.Config) { c.VibedAuth = "keeper" }), wantErr: "unset HIVED_VIBED_TOKEN_FILE"},
		{name: "keeper tokens with local-docker", cfg: change(func(c *config.Config) {
			c.Executor, c.KeeperContainer, c.MindContainer = "local-docker", "k", "m"
			c.VibedURL, c.VibedTokenFile, c.VibedStopGrace, c.VibedAuth = "", "", 0, "keeper"
		}), wantErr: "HIVED_VIBED_"},
		{name: "no token file", cfg: change(func(c *config.Config) { c.VibedTokenFile = "" }), wantErr: "HIVED_VIBED_TOKEN_FILE"},
		{name: "missing token file", cfg: change(func(c *config.Config) { c.VibedTokenFile = tokenFile + ".none" }), wantErr: "HIVED_VIBED_TOKEN_FILE"},
		{name: "empty token file", cfg: change(func(c *config.Config) { c.VibedTokenFile = empty }), wantErr: "empty"},
		{name: "keeper not a service", cfg: change(func(c *config.Config) { c.CellKeeperURL = "http://keeper:8080" }), wantErr: "HIVED_CELL_KEEPER_URL"},
		{name: "mind not a service", cfg: change(func(c *config.Config) { c.MindEndpoint = "http://mind:7777" }), wantErr: "HIVED_MIND_ENDPOINT"},
		{name: "mind container", cfg: change(func(c *config.Config) { c.MindContainer = "mind-1" }), wantErr: "local-docker"},
		{name: "mind without key", cfg: change(func(c *config.Config) { c.MindSigningKeyFile = "" }), wantErr: "needs both"},
		{name: "keeper container", cfg: change(func(c *config.Config) { c.KeeperContainer = "k" }), wantErr: "local-docker"},
		{name: "host access", cfg: change(func(c *config.Config) { c.EngineAllowHostAccess = true }), wantErr: "local-docker"},
		{name: "same host", cfg: change(func(c *config.Config) { c.MindEndpoint = "http://hived-keeper.hived:7777" }), wantErr: "different host names"},
		{name: "vibed settings with local-docker", cfg: change(func(c *config.Config) {
			c.Executor, c.KeeperContainer, c.MindContainer = "local-docker", "k", "m"
		}), wantErr: "HIVED_VIBED_"},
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
			v := plan.vibed
			if plan.executor != "vibed" || v.URL != "https://vibed.example" || v.Token != "vibed-token" || v.HiveName != "h" ||
				v.StopGrace != 30*time.Second || !slices.Equal(v.Services, tc.wantServices) || len(plan.engine.Peers) != 0 {
				t.Fatalf("plan = %+v", plan)
			}
			if (plan.memory != nil) != (tc.cfg.MindEndpoint != "") {
				t.Fatalf("memory = %v", plan.memory)
			}
		})
	}
}

// TestPlanVibedKeeperTokens: with HIVED_VIBED_AUTH=keeper the Executor
// presents the Keeper's own tokens for vibeD, a Run token for the Cell it
// creates and an operator token for all Colonies otherwise, and no static
// token at all.
func TestPlanVibedKeeperTokens(t *testing.T) {
	key := identity.GenerateSigningKey()
	cfg := config.Config{HiveName: "h", VibedURL: "https://vibed.example", VibedAuth: "keeper", CellKeeperURL: "http://hived-keeper.hived:8080"}
	v, err := planVibed(cfg, identity.NewIssuer("h", key))
	if err != nil {
		t.Fatal(err)
	}
	if v.Token != "" || v.Tokens == nil {
		t.Fatalf("plan = %+v", v)
	}
	verifier, err := identity.NewAudienceVerifier("h", identity.AudienceVibeD, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	ada := identity.Person{Issuer: "https://id.example.com", Subject: "ada"}
	create, err := v.Tokens.Create(executor.CellSpec{ID: executor.CellID{Colony: "acme", Run: "r1", RunUID: "u", Attempt: 3}, Agent: "bot", OnBehalfOf: ada})
	if err != nil {
		t.Fatal(err)
	}
	p, err := verifier.Verify(context.Background(), create)
	if err != nil || p.Kind != identity.KindRun || p.Colony != "acme" || p.Run != "r1" || p.Attempt != 3 || p.OnBehalfOf != ada {
		t.Fatalf("create token = %+v, %v", p, err)
	}
	if !p.ExpiresAt.Before(time.Now().Add(vibedTokenTTL + time.Minute)) {
		t.Fatalf("create token lives until %v", p.ExpiresAt)
	}
	manage, err := v.Tokens.Manage()
	if err != nil {
		t.Fatal(err)
	}
	if p, err := verifier.Verify(context.Background(), manage); err != nil || p.Kind != identity.KindOperator || p.Colony != "" {
		t.Fatalf("manage token = %+v, %v", p, err)
	}
	// Neither is a token for the Keeper itself.
	keeper, _ := identity.NewTokenVerifier("h", key.Public())
	for _, tok := range []string{create, manage} {
		if _, err := keeper.Verify(context.Background(), tok); err == nil {
			t.Fatal("a token for vibeD works at the Keeper")
		}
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
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, []byte(testCAPEM(t)), 0o600); err != nil {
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
		{name: "a CA over plain http", cfg: change(func(c *config.Config) { c.MindCAFile = caFile }), wantErr: "need an https"},
		{name: "a server ID with no CA and no SPIFFE", cfg: change(func(c *config.Config) {
			c.MindEndpoint, c.MindServerID = "https://mind:7778", "spiffe://example.org/mindd"
		}), wantErr: "needs HIVED_MIND_CA_FILE"},
		{name: "a server ID that is not one", cfg: change(func(c *config.Config) {
			c.MindEndpoint, c.MindCAFile, c.MindServerID = "https://mind:7778", caFile, "mindd"
		}), wantErr: "HIVED_MIND_SERVER_ID"},
		{name: "a CA file that is not PEM", cfg: change(func(c *config.Config) {
			c.MindEndpoint, c.MindCAFile = "https://mind:7778", trusted
		}), wantErr: "no PEM"},
		{name: "a missing CA file", cfg: change(func(c *config.Config) {
			c.MindEndpoint, c.MindCAFile = "https://mind:7778", caFile+".none"
		}), wantErr: "HIVED_MIND_CA_FILE"},
		{name: "a CA and a server ID", cfg: change(func(c *config.Config) {
			c.MindEndpoint, c.MindCAFile, c.MindServerID = "https://mind:7778", caFile, "spiffe://example.org/mindd"
		})},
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
			l := plan.memory.layout
			if l.ServerID != tc.cfg.MindServerID || (l.CA != nil) != (tc.cfg.MindCAFile != "") {
				t.Fatalf("layout = %+v", l)
			}
			if l.CA != nil {
				want, _ := os.ReadFile(caFile)
				if pem, err := l.CA(); err != nil || pem != string(want) {
					t.Fatalf("CA = %q, %v", pem, err)
				}
			}
		})
	}
}

func TestPlanModels(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	keyFile := filepath.Join(dir, "signing")
	if err := identity.GenerateSigningKey().WriteFile(keyFile); err != nil {
		t.Fatal(err)
	}
	const secret = "sk-do-not-print-0123456789"
	apiKey, empty := file("api", secret+"\n"), file("empty", "\n")
	script, badScript := file("script", `[{"content":"x"}]`), file("bad", `{`)
	base := config.Config{
		HiveName: "h", SigningKeyFile: keyFile, Executor: "local-docker",
		KeeperContainer: "keeper-1", CellKeeperURL: "http://keeper:8080/",
	}
	for _, tc := range []struct {
		name      string
		change    func(*config.Config)
		providers []string
		wantErr   string
	}{
		{name: "none", change: func(*config.Config) {}},
		{name: "fake", change: func(c *config.Config) { c.ModelFake = true }, providers: []string{"fake"}},
		{name: "scripted fake", change: func(c *config.Config) { c.ModelFake, c.ModelFakeScript = true, script }, providers: []string{"fake"}},
		{name: "hosted", change: func(c *config.Config) {
			c.ModelBaseURL, c.ModelAPIKeyFile = "https://api.example.com/v1", apiKey
		}, providers: []string{"openai"}},
		{name: "local, named, with fake", change: func(c *config.Config) {
			c.ModelBaseURL, c.ModelProvider, c.ModelFake = "http://ollama:11434/v1", "ollama", true
		}, providers: []string{"fake", "ollama"}},
		{name: "key over http", change: func(c *config.Config) { c.ModelBaseURL, c.ModelAPIKeyFile = "http://api.example.com", apiKey }, wantErr: "unencrypted"},
		{name: "routed run tokens", change: func(c *config.Config) {
			c.ModelBaseURL, c.ModelProvider, c.ModelAuth = "https://routed.example/v1", "routed", "routed"
		}, providers: []string{"routed"}},
		{name: "routed run tokens and a key", change: func(c *config.Config) {
			c.ModelBaseURL, c.ModelAPIKeyFile, c.ModelAuth = "https://routed.example/v1", apiKey, "routed"
		}, wantErr: "unset HIVED_MODEL_API_KEY_FILE"},
		{name: "routed run tokens without URL", change: func(c *config.Config) { c.ModelAuth, c.ModelFake = "routed", true }, wantErr: "need HIVED_MODEL_BASE_URL"},
		{name: "key without URL", change: func(c *config.Config) { c.ModelAPIKeyFile, c.ModelFake = apiKey, true }, wantErr: "need HIVED_MODEL_BASE_URL"},
		{name: "empty key file", change: func(c *config.Config) { c.ModelBaseURL, c.ModelAPIKeyFile = "https://x", empty }, wantErr: "is empty"},
		{name: "missing key file", change: func(c *config.Config) { c.ModelBaseURL, c.ModelAPIKeyFile = "https://x", apiKey+".no" }, wantErr: "API_KEY_FILE"},
		{name: "taking the fake's name", change: func(c *config.Config) { c.ModelBaseURL, c.ModelProvider = "https://x", "fake" }, wantErr: "cannot be"},
		{name: "script without fake", change: func(c *config.Config) { c.ModelFakeScript = script }, wantErr: "needs HIVED_MODEL_FAKE"},
		{name: "bad script", change: func(c *config.Config) { c.ModelFake, c.ModelFakeScript = true, badScript }, wantErr: "FAKE_SCRIPT"},
		{name: "bad field", change: func(c *config.Config) { c.ModelFake, c.ModelMaxTokensField = true, "n" }, wantErr: "MAX_TOKENS_FIELD"},
		{name: "only the field", change: func(c *config.Config) { c.ModelMaxTokensField = "max_tokens" }, wantErr: "no model provider"},
		{name: "without an executor", change: func(c *config.Config) { c.ModelFake, c.Executor = true, "" }, wantErr: "without HIVED_EXECUTOR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.change(&cfg)
			plan, err := planScheduling(cfg)
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Fatalf("the error quotes the key: %v", err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := plan.providers(); !slices.Equal(got, tc.providers) || (got == nil) != (tc.providers == nil) {
				t.Fatalf("providers = %v, want %v", got, tc.providers)
			}
			if wantTokens := cfg.ModelAuth == "routed"; wantTokens != (plan.models != nil && plan.models.config.RunTokens["routed"] == identity.AudienceRouteD) {
				t.Fatalf("run tokens = %v", plan.models.config.RunTokens)
			}
			if plan.cellURL != "http://keeper:8080" {
				t.Fatalf("cell URL = %q", plan.cellURL)
			}
			// The key reaches no Cell: peers are the only thing a plan gives
			// the Executor.
			if printed := fmt.Sprintf("%+v", plan.engine); strings.Contains(printed, secret) {
				t.Fatal("the engine config holds the key")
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

func TestPlanTools(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	if err := identity.GenerateSigningKey().WriteFile(keyFile); err != nil {
		t.Fatal(err)
	}
	base := config.Config{
		HiveName: "h", SigningKeyFile: keyFile, Executor: "local-docker",
		KeeperContainer: "keeper-1", CellKeeperURL: "http://keeper:8080/",
	}
	for _, tc := range []struct {
		name      string
		change    func(*config.Config)
		allowed   []string
		retention time.Duration
		wantErr   string
	}{
		{name: "defaults allow no server", change: func(*config.Config) {}, retention: config.DefaultToolCallRetention},
		{name: "one server", change: func(c *config.Config) { c.ToolEndpoints = []string{"http://tools:9000/mcp"} },
			allowed: []string{"http://tools:9000/mcp"}, retention: config.DefaultToolCallRetention},
		{name: "retention", change: func(c *config.Config) { c.ToolCallRetention = time.Hour }, retention: time.Hour},
		{name: "bad endpoint", change: func(c *config.Config) { c.ToolEndpoints = []string{"tools:9000"} }, wantErr: "HIVED_TOOL_ENDPOINTS"},
		{name: "credentials in an endpoint", change: func(c *config.Config) { c.ToolEndpoints = []string{"http://u:p@tools/mcp"} }, wantErr: "credentials"},
		{name: "without an executor", change: func(c *config.Config) {
			c.Executor, c.ToolEndpoints = "", []string{"http://tools:9000/mcp"}
		}, wantErr: "HIVED_TOOL_* has no effect"},
		{name: "retention without an executor", change: func(c *config.Config) { c.Executor, c.ToolCallRetention = "", time.Hour }, wantErr: "HIVED_TOOL_* has no effect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.change(&cfg)
			plan, err := planScheduling(cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := plan.tools.endpoints.Entries(); !slices.Equal(got, tc.allowed) || (len(got) == 0) != (len(tc.allowed) == 0) {
				t.Fatalf("allowed = %v, want %v", got, tc.allowed)
			}
			if plan.tools.retention != tc.retention {
				t.Fatalf("retention = %v, want %v", plan.tools.retention, tc.retention)
			}
		})
	}
}
