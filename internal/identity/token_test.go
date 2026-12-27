package identity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
)

func newPair(t *testing.T) (*Issuer, *TokenVerifier, SigningKey) {
	t.Helper()
	key := GenerateSigningKey()
	v, err := NewTokenVerifier("hive-a", key.Public())
	if err != nil {
		t.Fatalf("NewTokenVerifier: %v", err)
	}
	return NewIssuer("hive-a", key), v, key
}

func runGrant(ttl time.Duration) RunGrant {
	return RunGrant{Colony: "acme", Run: "run-1", Attempt: 2, Agent: "bot", TTL: ttl}
}

func TestIssueAndVerify(t *testing.T) {
	iss, v, _ := newPair(t)
	tests := []struct {
		name  string
		issue func() (string, error)
		want  Principal
	}{
		{"colony operator", func() (string, error) {
			return iss.Operator(OperatorGrant{Subject: "alice", Colony: "acme", TTL: time.Hour})
		}, Principal{Kind: KindOperator, Subject: "alice", Colony: "acme"}},
		{"hive operator", func() (string, error) {
			return iss.Operator(OperatorGrant{Subject: "root", AllColonies: true, TTL: time.Hour})
		}, Principal{Kind: KindOperator, Subject: "root"}},
		{"bootstrap", func() (string, error) { return iss.Bootstrap(runGrant(time.Minute)) },
			Principal{Kind: KindBootstrap, Subject: "run-1", Colony: "acme", Run: "run-1", Attempt: 2}},
		{"run", func() (string, error) { return iss.Run(runGrant(time.Hour)) },
			Principal{Kind: KindRun, Subject: "run-1", Colony: "acme", Run: "run-1", Attempt: 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := tc.issue()
			if err != nil {
				t.Fatalf("issue: %v", err)
			}
			got, err := v.Verify(context.Background(), tok)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if left := time.Until(got.ExpiresAt); left <= 0 || left > time.Hour {
				t.Fatalf("expires in %s", left)
			}
			got.ExpiresAt = time.Time{}
			if got != tc.want {
				t.Fatalf("Principal = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestIssueRejectsIncoherentGrants(t *testing.T) {
	iss, _, _ := newPair(t)
	op := func(g OperatorGrant) func() (string, error) {
		return func() (string, error) { return iss.Operator(g) }
	}
	run := func(mutate func(*RunGrant)) func() (string, error) {
		return func() (string, error) {
			g := runGrant(time.Hour)
			mutate(&g)
			return iss.Run(g)
		}
	}
	tests := map[string]func() (string, error){
		"operator without scope":    op(OperatorGrant{Subject: "a", TTL: time.Hour}),
		"operator with both scopes": op(OperatorGrant{Subject: "a", Colony: "acme", AllColonies: true, TTL: time.Hour}),
		"operator without subject":  op(OperatorGrant{Colony: "acme", TTL: time.Hour}),
		"operator without ttl":      op(OperatorGrant{Subject: "a", Colony: "acme"}),
		"run without colony":        run(func(g *RunGrant) { g.Colony = "" }),
		"run without run":           run(func(g *RunGrant) { g.Run = "" }),
		"run without attempt":       run(func(g *RunGrant) { g.Attempt = 0 }),
		"run ttl too long":          run(func(g *RunGrant) { g.TTL = MaxRunTTL + time.Second }),
		"bootstrap ttl too long":    func() (string, error) { return iss.Bootstrap(runGrant(MaxBootstrapTTL + time.Second)) },
	}
	for name, issue := range tests {
		t.Run(name, func(t *testing.T) {
			if tok, err := issue(); err == nil {
				t.Fatalf("issued %q, want an error", tok)
			}
		})
	}
}

// forge signs an arbitrary token with key, bypassing the Issuer, to check
// that Verify does not rely on the Issuer having behaved.
func forge(t *testing.T, key SigningKey, mutate func(claims map[string]any)) string {
	t.Helper()
	now := time.Now().UTC()
	c := map[string]any{
		"iss": KeeperIssuer, "sub": "x", "use": "operator", "hive": "hive-a", "colony": "acme",
		"iat": now.Format(time.RFC3339), "nbf": now.Format(time.RFC3339),
		"exp": now.Add(time.Hour).Format(time.RFC3339),
	}
	mutate(c)
	tok := paseto.NewToken()
	for k, val := range c {
		if err := tok.Set(k, val); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
	}
	tok.SetFooter([]byte(`{"kid":"` + key.Public().ID + `"}`))
	return tok.V4Sign(key.secret, nil)
}

func TestVerifyRejects(t *testing.T) {
	iss, v, key := newPair(t)
	valid, err := iss.Operator(OperatorGrant{Subject: "a", Colony: "acme", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// The control: an unmodified forged token is accepted, so each rejection
	// below is caused by its mutation alone.
	if _, err := v.Verify(context.Background(), forge(t, key, func(map[string]any) {})); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}

	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	set := func(k string, val any) string { return forge(t, key, func(c map[string]any) { c[k] = val }) }
	del := func(k string) string { return forge(t, key, func(c map[string]any) { delete(c, k) }) }

	otherIssuer, _, _ := newPair(t)
	wrongKey, err := otherIssuer.Operator(OperatorGrant{Subject: "a", Colony: "acme", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// A different key's signature presented under the trusted key's ID.
	stranger := GenerateSigningKey()
	spoofedKID := func() string {
		tok := paseto.NewToken()
		tok.SetIssuer(KeeperIssuer)
		tok.SetExpiration(time.Now().Add(time.Hour))
		tok.SetFooter([]byte(`{"kid":"` + key.Public().ID + `"}`))
		return tok.V4Sign(stranger.secret, nil)
	}()
	mind, err := NewMemoryIssuer(key).Issue(MemoryGrant{
		Tenant: "acme", Namespaces: []string{"kv/a"}, Ops: []string{"kv.get"}, TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	tests := map[string]string{
		"empty":          "",
		"garbage":        "not-a-token",
		"truncated":      valid[:len(valid)/2],
		"oversized":      valid + strings.Repeat("a", maxTokenBytes),
		"unknown key":    wrongKey,
		"spoofed key id": spoofedKID,
		"mind token, even if signed with a trusted key": mind,
		"expired":                    set("exp", past),
		"no expiry":                  del("exp"),
		"not yet valid":              set("nbf", future),
		"wrong issuer":               set("iss", "someone-else"),
		"another service's audience": set("aud", AudienceMindD),
		"a tool's audience":          set("aud", ToolAudience("acme", "search")),
		"an unknown audience":        set("aud", "everyone"),
		"other hive":                 set("hive", "hive-b"),
		"no subject":                 del("sub"),
		"unknown use":                set("use", "admin"),
		"dev use":                    set("use", string(KindInsecureDev)),
		"no use":                     del("use"),
		"operator without a scope":   del("colony"),
		"run without attempt": forge(t, key, func(c map[string]any) {
			c["use"], c["run"] = "run", "run-1"
		}),
		"run claiming all colonies": forge(t, key, func(c map[string]any) {
			c["use"], c["run"], c["attempt"], c["allColonies"] = "run", "run-1", 1, true
		}),
	}
	for name, tok := range tests {
		t.Run(name, func(t *testing.T) {
			p, err := v.Verify(context.Background(), tok)
			if err == nil {
				t.Fatalf("accepted as %+v", p)
			}
			if tok != "" && strings.Contains(err.Error(), tok) {
				t.Fatal("error message contains the token")
			}
		})
	}
}

func TestKeyRotation(t *testing.T) {
	oldKey, newKey := GenerateSigningKey(), GenerateSigningKey()
	grant := OperatorGrant{Subject: "a", Colony: "acme", TTL: time.Hour}
	oldTok, err := NewIssuer("h", oldKey).Operator(grant)
	if err != nil {
		t.Fatal(err)
	}
	newTok, err := NewIssuer("h", newKey).Operator(grant)
	if err != nil {
		t.Fatal(err)
	}

	overlap, err := NewTokenVerifier("h", newKey.Public(), oldKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{oldTok, newTok} {
		if _, err := overlap.Verify(context.Background(), tok); err != nil {
			t.Fatalf("during overlap: %v", err)
		}
	}

	// Removing the old key is how M1 cuts off its tokens early.
	after, err := NewTokenVerifier("h", newKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := after.Verify(context.Background(), oldTok); err == nil {
		t.Fatal("token signed by a removed key was accepted")
	}
}

func TestSigningKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keeper.key")
	key := GenerateSigningKey()
	if err := key.WriteFile(path); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	if err := GenerateSigningKey().WriteFile(path); err == nil {
		t.Fatal("WriteFile replaced an existing key")
	}
	loaded, err := LoadSigningKey(path)
	if err != nil {
		t.Fatalf("LoadSigningKey: %v", err)
	}
	if loaded.Public().ID != key.Public().ID {
		t.Fatal("loaded key differs from the written one")
	}

	trusted := filepath.Join(t.TempDir(), "trusted")
	content := "# previous key\n\n" + key.Public().Hex + "\n"
	if err := os.WriteFile(trusted, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := LoadPublicKeys(trusted)
	if err != nil || len(keys) != 1 || keys[0].ID != key.Public().ID {
		t.Fatalf("LoadPublicKeys = %v, %v", keys, err)
	}
}

func TestMemoryIssuer(t *testing.T) {
	key := GenerateSigningKey()
	m := NewMemoryIssuer(key)
	good := MemoryGrant{
		Tenant: "acme", Agent: "bot",
		Namespaces: []string{"kv/scratchpad", "episodic/events"},
		Ops:        []string{"kv.get", "episodic.append"},
		TTL:        time.Hour,
	}
	tok, err := m.Issue(good)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	parser := paseto.MakeParser([]paseto.Rule{paseto.NotExpired(), paseto.IssuedBy("mindd")})
	parsed, err := parser.ParseV4Public(key.Public().key, tok, nil)
	if err != nil {
		t.Fatalf("parse as mindD would: %v", err)
	}
	var namespaces []string
	if err := parsed.Get("namespaces", &namespaces); err != nil || len(namespaces) != 2 {
		t.Fatalf("namespaces = %v, %v", namespaces, err)
	}

	tests := map[string]func(*MemoryGrant){
		"no tenant":       func(g *MemoryGrant) { g.Tenant = "" },
		"no namespaces":   func(g *MemoryGrant) { g.Namespaces = nil },
		"no ops":          func(g *MemoryGrant) { g.Ops = nil },
		"everything":      func(g *MemoryGrant) { g.Namespaces = []string{"*"} },
		"block wildcard":  func(g *MemoryGrant) { g.Namespaces = []string{"episodic/*"} },
		"prefix wildcard": func(g *MemoryGrant) { g.Namespaces = []string{"kv/tool-*"} },
		"bare block":      func(g *MemoryGrant) { g.Namespaces = []string{"kv"} },
		"empty namespace": func(g *MemoryGrant) { g.Namespaces = []string{""} },
		"all ops":         func(g *MemoryGrant) { g.Ops = []string{"*"} },
		"bare verb":       func(g *MemoryGrant) { g.Ops = []string{"put"} },
		"op wildcard":     func(g *MemoryGrant) { g.Ops = []string{"kv.*"} },
		"admin op":        func(g *MemoryGrant) { g.Ops = []string{"admin.inspect"} },
		"no ttl":          func(g *MemoryGrant) { g.TTL = 0 },
		"ttl too long":    func(g *MemoryGrant) { g.TTL = MaxMemoryTTL + time.Second },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			g := good
			mutate(&g)
			if _, err := m.Issue(g); err == nil {
				t.Fatalf("issued a token for %+v", g)
			}
		})
	}
}
