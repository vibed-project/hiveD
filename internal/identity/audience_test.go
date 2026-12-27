package identity

import (
	"context"
	"strings"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
)

func TestValidAudience(t *testing.T) {
	tests := map[string]bool{
		AudienceKeeper:                          true,
		AudienceRouteD:                          true,
		AudienceVibeD:                           true,
		AudienceStewarD:                         true,
		AudienceMindD:                           true,
		ToolAudience("acme", "search"):          true,
		"tool:acme/web.search-2":                true,
		"":                                      false,
		"hived-keeper":                          false,
		"MINDD":                                 false,
		"tool:":                                 false,
		"tool:acme":                             false,
		"tool:acme/":                            false,
		"tool:/search":                          false,
		"tool:acme/search/x":                    false,
		"tool:Acme/search":                      false,
		"tool:acme/*":                           false,
		"tool:acme/" + strings.Repeat("a", 254): false,
	}
	for aud, want := range tests {
		if got := ValidAudience(aud); got != want {
			t.Errorf("ValidAudience(%q) = %v, want %v", aud, got, want)
		}
	}
}

// audienceOf reads the aud claim of a token this package issued.
func audienceOf(t *testing.T, key SigningKey, token string) string {
	t.Helper()
	tok, err := paseto.NewParserWithoutExpiryCheck().ParseV4Public(key.Public().key, token, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	aud, err := tok.GetAudience()
	if err != nil {
		t.Fatalf("no aud: %v", err)
	}
	return aud
}

func TestKeeperTokensCarryTheKeeperAudience(t *testing.T) {
	iss, _, key := newPair(t)
	issue := map[string]func() (string, error){
		"operator": func() (string, error) {
			return iss.Operator(OperatorGrant{Subject: "a", Colony: "acme", TTL: time.Hour})
		},
		"bootstrap": func() (string, error) { return iss.Bootstrap(runGrant(time.Minute)) },
		"run":       func() (string, error) { return iss.Run(runGrant(time.Hour)) },
	}
	for name, f := range issue {
		tok, err := f()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if aud := audienceOf(t, key, tok); aud != AudienceKeeper {
			t.Errorf("%s token aud = %q, want %q", name, aud, AudienceKeeper)
		}
	}
}

// TestATokenForOneServiceIsRefusedByEveryOther is issue #73's acceptance: a
// token minted for one tool is refused by another tool and by the Keeper.
func TestATokenForOneServiceIsRefusedByEveryOther(t *testing.T) {
	iss, keeper, key := newPair(t)
	verifier := func(aud string) *TokenVerifier {
		v, err := NewAudienceVerifier("hive-a", aud, key.Public())
		if err != nil {
			t.Fatalf("NewAudienceVerifier(%q): %v", aud, err)
		}
		return v
	}
	search, other := ToolAudience("acme", "search"), ToolAudience("acme", "other")
	verifiers := map[string]Verifier{
		AudienceKeeper:  keeper,
		AudienceMindD:   verifier(AudienceMindD),
		AudienceStewarD: verifier(AudienceStewarD),
		AudienceRouteD:  verifier(AudienceRouteD),
		AudienceVibeD:   verifier(AudienceVibeD),
		search:          verifier(search),
		other:           verifier(other),
		// The same tool name in another Colony is another audience.
		ToolAudience("globex", "search"): verifier(ToolAudience("globex", "search")),
	}
	for minted := range verifiers {
		tok, err := iss.RunFor(runGrant(time.Hour), minted)
		if err != nil {
			t.Fatalf("RunFor(%q): %v", minted, err)
		}
		for aud, v := range verifiers {
			p, err := v.Verify(context.Background(), tok)
			if aud == minted {
				if err != nil {
					t.Errorf("token for %q refused by its own audience: %v", minted, err)
				} else if p.Kind != KindRun || p.Run != "run-1" {
					t.Errorf("token for %q verified as %+v", minted, p)
				}
				continue
			}
			if err == nil {
				t.Errorf("token for %q accepted by %q", minted, aud)
			} else if !strings.Contains(err.Error(), "audience") {
				t.Errorf("token for %q refused by %q for another reason: %v", minted, aud, err)
			}
		}
	}
}

func TestAudienceVerifierStillChecksEverythingElse(t *testing.T) {
	_, _, key := newPair(t)
	v, err := NewAudienceVerifier("hive-a", AudienceStewarD, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	other := GenerateSigningKey()
	tests := map[string]string{
		"no audience":    forge(t, key, func(c map[string]any) {}),
		"wrong issuer":   forge(t, key, func(c map[string]any) { c["aud"], c["iss"] = AudienceStewarD, "someone-else" }),
		"expired":        forge(t, key, func(c map[string]any) { c["aud"], c["exp"] = AudienceStewarD, past }),
		"other hive":     forge(t, key, func(c map[string]any) { c["aud"], c["hive"] = AudienceStewarD, "hive-b" }),
		"unknown kid":    forge(t, other, func(c map[string]any) { c["aud"] = AudienceStewarD }),
		"wrong audience": forge(t, key, func(c map[string]any) { c["aud"] = AudienceKeeper }),
	}
	// The control: the same forged token with the right audience passes.
	if _, err := v.Verify(context.Background(), forge(t, key, func(c map[string]any) { c["aud"] = AudienceStewarD })); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}
	for name, tok := range tests {
		if p, err := v.Verify(context.Background(), tok); err == nil {
			t.Errorf("%s: accepted as %+v", name, p)
		}
	}
}

// TestKeeperAcceptsTokensWithoutAnAudience keeps operator tokens issued before
// the aud claim working until they expire. Only the Keeper's own verifier does.
func TestKeeperAcceptsTokensWithoutAnAudience(t *testing.T) {
	_, keeper, key := newPair(t)
	legacy := forge(t, key, func(map[string]any) {})
	if _, err := keeper.Verify(context.Background(), legacy); err != nil {
		t.Fatalf("Keeper refused a token without aud: %v", err)
	}
}

func TestInvalidAudiencesAreRefused(t *testing.T) {
	iss, _, key := newPair(t)
	for _, aud := range []string{"", "everyone", "tool:acme", "tool:*/search"} {
		if _, err := iss.RunFor(runGrant(time.Hour), aud); err == nil {
			t.Errorf("RunFor(%q) issued a token", aud)
		}
		if _, err := NewAudienceVerifier("hive-a", aud, key.Public()); err == nil {
			t.Errorf("NewAudienceVerifier(%q) accepted", aud)
		}
	}
}
