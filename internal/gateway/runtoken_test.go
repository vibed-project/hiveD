package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
)

// authUpstream is an OpenAI-compatible provider that keeps the Authorization
// header of every call.
func authUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), auth...)
	}
}

// TestRouteDGetsARunToken: with run tokens for the provider, every model
// call carries a Run token minted for routeD alone, naming the Run, instead
// of the provider's key.
func TestRouteDGetsARunToken(t *testing.T) {
	srv, seen := authUpstream(t)
	provider, err := gateway.NewOpenAI(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	key := identity.GenerateSigningKey()
	h := newHarness(t, map[string]gateway.Provider{"p": provider}, "", func(c *gateway.Config) {
		c.RunTokens = map[string]string{"p": identity.AudienceRouteD}
		c.Issuer = identity.NewIssuer(hive, key)
	})
	cellToken := h.token("r1", 1)
	h.expect(h.call(cellToken, hello), 200, "")

	auth := seen()
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer v4.public.") {
		t.Fatalf("Authorization = %v", auth)
	}
	tok := strings.TrimPrefix(auth[0], "Bearer ")
	if tok == cellToken {
		t.Fatal("the Cell's own token was forwarded")
	}
	routed, err := identity.NewAudienceVerifier(hive, identity.AudienceRouteD, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	p, err := routed.Verify(context.Background(), tok)
	if err != nil || p.Kind != identity.KindRun || p.Colony != "acme" || p.Run != "r1" || p.Attempt != 1 {
		t.Fatalf("token = %+v, %v", p, err)
	}
	if p.ExpiresAt.After(time.Now().Add(gateway.DefaultCallTimeout + 2*time.Minute)) {
		t.Fatalf("the token lives until %v", p.ExpiresAt)
	}
	// It is good for routeD only.
	for _, aud := range []string{identity.AudienceKeeper, identity.AudienceVibeD, identity.AudienceMindD} {
		v, _ := identity.NewAudienceVerifier(hive, aud, key.Public())
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Fatalf("the token works at %s", aud)
		}
	}
}

// TestAProviderKeyIsSentByDefault: without run tokens nothing changes.
func TestAProviderKeyIsSentByDefault(t *testing.T) {
	srv, seen := authUpstream(t)
	provider, err := gateway.NewOpenAI(srv.URL, "sk-test")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, map[string]gateway.Provider{"p": provider}, "")
	h.expect(h.call(h.token("r1", 1), hello), 200, "")
	if auth := seen(); len(auth) != 1 || auth[0] != "Bearer sk-test" {
		t.Fatalf("Authorization = %v", auth)
	}
}

func TestRunTokensConfig(t *testing.T) {
	stub := map[string]gateway.Provider{"p": &gateway.Fake{}}
	issuer := identity.NewIssuer(hive, identity.GenerateSigningKey())
	for name, cfg := range map[string]gateway.Config{
		"an unknown provider": {Providers: stub, RunTokens: map[string]string{"other": "routed"}, Issuer: issuer},
		"the Keeper audience": {Providers: stub, RunTokens: map[string]string{"p": "hived"}, Issuer: issuer},
		"an unknown audience": {Providers: stub, RunTokens: map[string]string{"p": "elsewhere"}, Issuer: issuer},
		"no issuer":           {Providers: stub, RunTokens: map[string]string{"p": "routed"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := gateway.New(cfg, nil, nil, nil, nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
