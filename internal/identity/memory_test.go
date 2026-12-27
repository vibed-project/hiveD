package identity

import (
	"strings"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
)

func confinedGrant() MemoryGrant {
	return MemoryGrant{
		Tenant: "acme", Agent: "bot",
		Namespaces:  []string{"kv/state", "episodic/log"},
		Ops:         []string{"kv.get", "episodic.append"},
		KeyPrefixes: map[string][]string{"kv/state": {"run/u1/"}, "episodic/log": {"run/u1"}},
		TTL:         time.Hour,
	}
}

func TestMemoryTokenCarriesKeyPrefixes(t *testing.T) {
	key := GenerateSigningKey()
	tok, err := NewMemoryIssuer(key).Issue(confinedGrant())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := paseto.NewParser().ParseV4Public(key.Public().key, tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string][]string
	if err := parsed.Get("key_prefixes", &got); err != nil {
		t.Fatalf("key_prefixes: %v", err)
	}
	if len(got) != 2 || got["kv/state"][0] != "run/u1/" || got["episodic/log"][0] != "run/u1" {
		t.Fatalf("key_prefixes = %v", got)
	}

	// Without prefixes the claim is left out, as before.
	g := confinedGrant()
	g.KeyPrefixes = nil
	tok, err = NewMemoryIssuer(key).Issue(g)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err = paseto.NewParser().ParseV4Public(key.Public().key, tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := parsed.Get("key_prefixes", &got); err == nil {
		t.Fatal("a token without prefixes carries key_prefixes")
	}
}

func TestMemoryTokenRefusesBadKeyPrefixes(t *testing.T) {
	many := map[string][]string{}
	for i := range 33 {
		many["kv/n"+strings.Repeat("x", i)] = []string{"p"}
	}
	tests := map[string]func(*MemoryGrant){
		"a namespace the token lacks": func(g *MemoryGrant) { g.KeyPrefixes["kv/other"] = []string{"run/u1/"} },
		"an empty list":               func(g *MemoryGrant) { g.KeyPrefixes["kv/state"] = nil },
		"an empty prefix":             func(g *MemoryGrant) { g.KeyPrefixes["kv/state"] = []string{""} },
		"a long prefix":               func(g *MemoryGrant) { g.KeyPrefixes["kv/state"] = []string{strings.Repeat("a", 257)} },
		"too many prefixes":           func(g *MemoryGrant) { g.KeyPrefixes["kv/state"] = make([]string, 17) },
		"too many namespaces":         func(g *MemoryGrant) { g.KeyPrefixes = many },
	}
	for name, mutate := range tests {
		g := confinedGrant()
		mutate(&g)
		if _, err := NewMemoryIssuer(GenerateSigningKey()).Issue(g); err == nil {
			t.Errorf("%s: issued", name)
		}
	}
}

// TestMemoryTokenIsForMindD: a mindD token names mindD as its audience, so a
// mindD with audience: mindd accepts it, and the parser below, which wants
// that audience, does too. It is never a Keeper token.
func TestMemoryTokenIsForMindD(t *testing.T) {
	key := GenerateSigningKey()
	tok, err := NewMemoryIssuer(key).Issue(confinedGrant())
	if err != nil {
		t.Fatal(err)
	}
	p := paseto.NewParser()
	p.AddRule(paseto.ForAudience(AudienceMindD), paseto.IssuedBy("mindd"))
	if _, err := p.ParseV4Public(key.Public().key, tok, nil); err != nil {
		t.Fatalf("not a token for mindD: %v", err)
	}
	for _, aud := range []string{AudienceKeeper, AudienceRouteD, AudienceStewarD} {
		other := paseto.NewParser()
		other.AddRule(paseto.ForAudience(aud))
		if _, err := other.ParseV4Public(key.Public().key, tok, nil); err == nil {
			t.Fatalf("a mindD token passes as one for %s", aud)
		}
	}
	keeper, err := NewTokenVerifier("h", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keeper.Verify(t.Context(), tok); err == nil {
		t.Fatal("the Keeper accepts a mindD token")
	}
}
