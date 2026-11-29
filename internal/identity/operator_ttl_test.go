package identity

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
)

const week = 7 * 24 * time.Hour

func TestOperatorLifetimeIsCappedAtIssue(t *testing.T) {
	iss, v, _ := newPair(t)
	// Stated independently of the constant: changing the cap is a decision.
	if MaxOperatorTTL != week {
		t.Fatalf("MaxOperatorTTL = %s", MaxOperatorTTL)
	}
	longest, err := iss.Operator(OperatorGrant{Subject: "alice", Colony: "acme", TTL: week})
	if err != nil {
		t.Fatalf("the longest allowed lifetime was refused: %v", err)
	}
	if _, err := v.Verify(context.Background(), longest); err != nil {
		t.Fatalf("the longest allowed token was not accepted: %v", err)
	}
	for _, g := range []OperatorGrant{
		{Subject: "alice", Colony: "acme", TTL: week + time.Second},
		{Subject: "root", AllColonies: true, TTL: 365 * 24 * time.Hour},
	} {
		if _, err := iss.Operator(g); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Errorf("ttl %s: err = %v, want a refusal", g.TTL, err)
		}
	}
}

// operatorToken signs an operator token with chosen times, as an earlier
// release or another signer holding the key could.
func operatorToken(t *testing.T, key SigningKey, issuedAt *time.Time, expires time.Time) string {
	t.Helper()
	raw, err := json.Marshal(claims{Use: KindOperator, Hive: "hive-a", Colony: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	footer, err := json.Marshal(tokenFooter{KeyID: key.Public().ID})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := paseto.NewTokenFromClaimsJSON(raw, footer)
	if err != nil {
		t.Fatal(err)
	}
	tok.SetIssuer(KeeperIssuer)
	tok.SetSubject("alice")
	if issuedAt != nil {
		tok.SetIssuedAt(*issuedAt)
	}
	tok.SetNotBefore(time.Now().Add(-time.Hour))
	tok.SetExpiration(expires)
	return tok.V4Sign(key.secret, nil)
}

func TestOperatorLifetimeIsCappedAtVerification(t *testing.T) {
	_, v, key := newPair(t)
	now := time.Now()
	at := func(d time.Duration) *time.Time { x := now.Add(d); return &x }
	for _, tc := range []struct {
		name     string
		issuedAt *time.Time
		expires  time.Duration
		accepted bool
	}{
		{name: "a day", issuedAt: at(0), expires: 24 * time.Hour, accepted: true},
		// The issuer's clock may run slightly ahead of the verifier's.
		{name: "full length from a clock 30s ahead", issuedAt: at(30 * time.Second), expires: week + 30*time.Second, accepted: true},
		{name: "issued for 30 days", issuedAt: at(0), expires: 30 * 24 * time.Hour},
		// Little time is left, but it was issued for too long.
		{name: "issued for 30 days, nearly over", issuedAt: at(-29 * 24 * time.Hour), expires: 24 * time.Hour},
		// A later issue time must not hide how long the token still works.
		{name: "issue time in the future", issuedAt: at(29 * 24 * time.Hour), expires: 30 * 24 * time.Hour},
		{name: "no issue time", expires: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), operatorToken(t, key, tc.issuedAt, now.Add(tc.expires)))
			if (err == nil) != tc.accepted {
				t.Fatalf("err = %v, want accepted = %v", err, tc.accepted)
			}
		})
	}
}
