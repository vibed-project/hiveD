package identity_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"

	"github.com/vibed-project/hiveD/internal/identity"
)

// idp is a test OIDC issuer that can be taken down.
type idp struct {
	url  string
	key  *ecdsa.PrivateKey
	down atomic.Bool
	hits atomic.Int32
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key}
	s := &oidctest.Server{
		PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "k1", Algorithm: oidc.ES256}},
		Algorithms: []string{oidc.ES256},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		if p.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		s.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.SetIssuer(srv.URL)
	p.url = srv.URL
	return p
}

// sign makes a token with the given claims over sensible defaults; a nil
// value removes a default.
func (p *idp) sign(t *testing.T, kid string, claims map[string]any) string {
	t.Helper()
	c := map[string]any{
		"iss": p.url, "aud": "hived-cli", "sub": "ada", "hived_colonies": []string{"acme"},
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}
	for k, v := range claims {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return oidctest.SignIDToken(p.key, kid, oidc.ES256, string(b))
}

func oidcVerifier(t *testing.T, p *idp) *identity.OIDCVerifier {
	t.Helper()
	v, err := identity.NewOIDCVerifier(identity.OIDCConfig{Issuer: p.url, Audience: "hived-cli"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOIDCTokensMakeAPersonAnOperator(t *testing.T) {
	p := newIDP(t)
	v := oidcVerifier(t, p)
	for name, tc := range map[string]struct {
		claims map[string]any
		colony string
	}{
		"one Colony in a list": {map[string]any{"hived_colonies": []string{"acme"}}, "acme"},
		"one Colony":           {map[string]any{"hived_colonies": "acme"}, "acme"},
		"every Colony":         {map[string]any{"hived_colonies": []string{"*"}}, ""},
		"an audience list":     {map[string]any{"aud": []string{"other", "hived-cli"}}, "acme"},
		"nbf within the skew":  {map[string]any{"nbf": time.Now().Add(30 * time.Second).Unix()}, "acme"},
		"exp within the skew":  {map[string]any{"exp": time.Now().Add(-30 * time.Second).Unix()}, "acme"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := v.Verify(context.Background(), p.sign(t, "k1", tc.claims))
			if err != nil {
				t.Fatal(err)
			}
			want := identity.Person{Issuer: p.url, Subject: "ada"}
			if got.Kind != identity.KindOperator || got.Person != want || got.Subject != "ada" || got.Colony != tc.colony {
				t.Fatalf("principal = %+v, want an operator for %+v in %q", got, want, tc.colony)
			}
			if !got.OnBehalfOf.IsZero() || got.Run != "" {
				t.Fatalf("principal = %+v, want no Run identity", got)
			}
		})
	}
}

func TestOIDCVerifierRefuses(t *testing.T) {
	p := newIDP(t)
	other := newIDP(t)
	v := oidcVerifier(t, p)
	for name, token := range map[string]string{
		"no token":                 "",
		"wrong issuer":             p.sign(t, "k1", map[string]any{"iss": "https://elsewhere.example"}),
		"another issuer's key":     other.sign(t, "k1", map[string]any{"iss": p.url}),
		"wrong audience":           p.sign(t, "k1", map[string]any{"aud": "someone-else"}),
		"no audience":              p.sign(t, "k1", map[string]any{"aud": nil}),
		"expired":                  p.sign(t, "k1", map[string]any{"exp": time.Now().Add(-2 * time.Minute).Unix()}),
		"no exp":                   p.sign(t, "k1", map[string]any{"exp": nil}),
		"not yet valid":            p.sign(t, "k1", map[string]any{"nbf": time.Now().Add(10 * time.Minute).Unix()}),
		"unknown kid":              p.sign(t, "k9", nil),
		"no subject":               p.sign(t, "k1", map[string]any{"sub": nil}),
		"no Colonies claim":        p.sign(t, "k1", map[string]any{"hived_colonies": nil}),
		"two Colonies":             p.sign(t, "k1", map[string]any{"hived_colonies": []string{"acme", "beta"}}),
		"no Colonies":              p.sign(t, "k1", map[string]any{"hived_colonies": []string{}}),
		"an invalid Colony":        p.sign(t, "k1", map[string]any{"hived_colonies": "Acme Corp"}),
		"a Colonies claim object":  p.sign(t, "k1", map[string]any{"hived_colonies": map[string]any{"acme": true}}),
		"alg none":                 unsigned(p.url),
		"a tampered payload":       tamper(p.sign(t, "k1", nil)),
		"a Keeper token in a JWT":  "v4.public.x.y",
		"a token that is too long": strings.Repeat("a", 9<<10) + ".b.c",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := v.Verify(context.Background(), token); err == nil {
				t.Fatalf("accepted: %+v", got)
			}
		})
	}
}

func unsigned(iss string) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return strings.TrimRight(base64URL(b), "=")
	}
	return enc(map[string]any{"alg": "none"}) + "." + enc(map[string]any{
		"iss": iss, "aud": "hived-cli", "sub": "ada", "hived_colonies": "*", "exp": time.Now().Add(time.Hour).Unix(),
	}) + "."
}

func tamper(token string) string {
	parts := strings.Split(token, ".")
	parts[1] = strings.TrimRight(base64URL([]byte(`{"iss":"x","sub":"mallory","hived_colonies":"*"}`)), "=")
	return strings.Join(parts, ".")
}

func TestOIDCIssuerDownFailsClosed(t *testing.T) {
	p := newIDP(t)
	v := oidcVerifier(t, p)
	token := p.sign(t, "k1", nil)

	p.down.Store(true)
	if got, err := v.Verify(context.Background(), token); err == nil {
		t.Fatalf("accepted while the issuer is down: %+v", got)
	}
	// Refusals in quick succession do not each ask the issuer again.
	before := p.hits.Load()
	for range 5 {
		if _, err := v.Verify(context.Background(), token); err == nil {
			t.Fatal("accepted while the issuer is down")
		}
	}
	if p.hits.Load() != before {
		t.Fatalf("the issuer was asked %d more times", p.hits.Load()-before)
	}
}

func TestOIDCVerifierStartsWithTheIssuerDown(t *testing.T) {
	p := newIDP(t)
	p.down.Store(true)
	now := time.Now()
	v, err := identity.NewOIDCVerifier(identity.OIDCConfig{Issuer: p.url, Audience: "hived-cli", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("a verifier must not need the issuer up to start: %v", err)
	}
	token := p.sign(t, "k1", nil)
	if _, err := v.Verify(context.Background(), token); err == nil {
		t.Fatal("accepted while the issuer is down")
	}
	p.down.Store(false)
	now = now.Add(11 * time.Second)
	if _, err := v.Verify(context.Background(), token); err != nil {
		t.Fatalf("still refused once the issuer is back: %v", err)
	}
}

func TestNewOIDCVerifierChecksItsConfig(t *testing.T) {
	for name, cfg := range map[string]identity.OIDCConfig{
		"no issuer":          {Audience: "a"},
		"plain http":         {Issuer: "http://idp.example", Audience: "a"},
		"an issuer with a ?": {Issuer: "https://idp.example/?x=1", Audience: "a"},
		"no audience":        {Issuer: "https://idp.example"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := identity.NewOIDCVerifier(cfg); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// TestVerifiersRouteByForm checks that Keeper tokens still verify with OIDC
// on, that each verifier sees only its own form, and that without OIDC a
// JWT is refused as before.
func TestVerifiersRouteByForm(t *testing.T) {
	p := newIDP(t)
	key := identity.GenerateSigningKey()
	kv, err := identity.NewTokenVerifier("h", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	op, err := identity.NewIssuer("h", key).Operator(identity.OperatorGrant{Subject: "ci", Colony: "acme", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	jwt := p.sign(t, "k1", nil)

	on := identity.Verifiers{Keeper: kv, OIDC: oidcVerifier(t, p)}
	if got, err := on.Verify(context.Background(), op); err != nil || got.Subject != "ci" || !got.Person.IsZero() {
		t.Fatalf("operator token with OIDC on: %+v, %v", got, err)
	}
	if got, err := on.Verify(context.Background(), jwt); err != nil || got.Person.Subject != "ada" {
		t.Fatalf("OIDC token: %+v, %v", got, err)
	}
	if len(on.PublicKeys()) != 1 {
		t.Fatal("the Keeper's keys are not published")
	}

	off := identity.Verifiers{Keeper: kv}
	if got, err := off.Verify(context.Background(), jwt); err == nil {
		t.Fatalf("an OIDC token was accepted with OIDC off: %+v", got)
	}
	if _, err := kv.Verify(context.Background(), jwt); err == nil {
		t.Fatal("the Keeper's verifier accepted a JWT")
	}
}

func base64URL(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
