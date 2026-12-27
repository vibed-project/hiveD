package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// DefaultColoniesClaim is the claim an OIDC token names a person's Colony in.
const DefaultColoniesClaim = "hived_colonies"

// AllColonies in the Colonies claim makes a person a hive-wide operator.
const AllColonies = "*"

// OIDCConfig is how the Keeper accepts operator sign-in from one OIDC issuer
// (hiveD#74). It is off unless Issuer is set.
type OIDCConfig struct {
	// Issuer is the issuer URL; its discovery document and key set are read
	// from it. Tokens must carry exactly this iss.
	Issuer string
	// Audience must be in a token's aud: the CLI's client ID for ID tokens,
	// or the API's audience for access tokens.
	Audience string
	// ColoniesClaim names the claim that grants Colonies: one Colony name,
	// or "*" for every Colony, as a string or a one-element list. Default
	// DefaultColoniesClaim.
	ColoniesClaim string
	// HTTPClient reaches the issuer. Default http.DefaultClient.
	HTTPClient *http.Client
	// Now is the clock. Default time.Now.
	Now func() time.Time
}

// discoveryRetry bounds how often a Keeper that could not read the issuer's
// discovery document tries again. Until it can, every OIDC token is refused.
const discoveryRetry = 10 * time.Second

// oidcAlgs are the signature algorithms accepted. "none" and HMAC never are.
var oidcAlgs = []string{oidc.RS256, oidc.RS384, oidc.RS512, oidc.ES256, oidc.ES384, oidc.ES512, oidc.PS256, oidc.PS384, oidc.PS512, oidc.EdDSA}

// OIDCVerifier turns an OIDC ID or access token (a JWT) from the configured
// issuer into an operator Principal that names the Person. It reads the
// issuer's discovery document on first use, not at startup, so a Keeper
// starts while its IdP is down; tokens are refused until it is reachable.
type OIDCVerifier struct {
	cfg OIDCConfig

	mu       sync.Mutex
	verifier *oidc.IDTokenVerifier
	failedAt time.Time
}

// NewOIDCVerifier checks cfg and returns a verifier for it.
func NewOIDCVerifier(cfg OIDCConfig) (*OIDCVerifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("identity: OIDC needs an issuer")
	}
	if err := (Person{Issuer: cfg.Issuer, Subject: "x"}).Validate(); err != nil {
		return nil, fmt.Errorf("identity: OIDC issuer %q: %w", cfg.Issuer, err)
	}
	if cfg.Audience == "" {
		return nil, errors.New("identity: OIDC needs an audience")
	}
	if cfg.ColoniesClaim == "" {
		cfg.ColoniesClaim = DefaultColoniesClaim
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &OIDCVerifier{cfg: cfg}, nil
}

// Issuer is the configured issuer URL.
func (v *OIDCVerifier) Issuer() string { return v.cfg.Issuer }

func (v *OIDCVerifier) idTokenVerifier(ctx context.Context) (*oidc.IDTokenVerifier, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.verifier != nil {
		return v.verifier, nil
	}
	if !v.failedAt.IsZero() && v.cfg.Now().Sub(v.failedAt) < discoveryRetry {
		return nil, errors.New("identity: OIDC issuer unreachable; retrying shortly")
	}
	// The provider keeps this context for fetching keys later, so it must
	// not be the request's.
	pctx := oidc.ClientContext(context.WithoutCancel(ctx), v.cfg.HTTPClient)
	dctx, cancel := context.WithTimeout(pctx, 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(dctx, v.cfg.Issuer)
	if err != nil {
		v.failedAt = v.cfg.Now()
		return nil, fmt.Errorf("identity: OIDC discovery: %w", err)
	}
	v.verifier = p.VerifierContext(pctx, &oidc.Config{
		ClientID:             v.cfg.Audience,
		SupportedSigningAlgs: oidcAlgs,
		// Expiry and not-before are checked below, with the same skew
		// as Keeper tokens.
		SkipExpiryCheck: true,
	})
	return v.verifier, nil
}

// Verify implements Verifier.
func (v *OIDCVerifier) Verify(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, errors.New("identity: no bearer token")
	}
	if len(token) > maxTokenBytes {
		return Principal{}, errors.New("identity: token too large")
	}
	iv, err := v.idTokenVerifier(ctx)
	if err != nil {
		return Principal{}, err
	}
	t, err := iv.Verify(ctx, token)
	if err != nil {
		return Principal{}, fmt.Errorf("identity: OIDC token: %w", err)
	}
	var times struct {
		Exp *json.Number `json:"exp"`
		Nbf *json.Number `json:"nbf"`
	}
	if err := t.Claims(&times); err != nil {
		return Principal{}, fmt.Errorf("identity: OIDC token claims: %w", err)
	}
	now := v.cfg.Now()
	if times.Exp == nil || !now.Add(-clockSkew).Before(t.Expiry) {
		return Principal{}, errors.New("identity: OIDC token expired")
	}
	if times.Nbf != nil {
		nbf, err := times.Nbf.Int64()
		if err != nil || time.Unix(nbf, 0).After(now.Add(clockSkew)) {
			return Principal{}, errors.New("identity: OIDC token not yet valid")
		}
	}
	person := Person{Issuer: t.Issuer, Subject: t.Subject}
	if person.Subject == "" {
		return Principal{}, errors.New("identity: OIDC token has no subject")
	}
	if err := person.Validate(); err != nil {
		return Principal{}, err
	}
	colony, err := v.colony(t)
	if err != nil {
		return Principal{}, err
	}
	return Principal{Kind: KindOperator, Subject: person.Subject, Person: person, Colony: colony, ExpiresAt: t.Expiry}, nil
}

// colony reads the Colonies claim: one Colony, or "" for every Colony.
func (v *OIDCVerifier) colony(t *oidc.IDToken) (string, error) {
	var all map[string]json.RawMessage
	if err := t.Claims(&all); err != nil {
		return "", fmt.Errorf("identity: OIDC token claims: %w", err)
	}
	raw, ok := all[v.cfg.ColoniesClaim]
	if !ok {
		return "", fmt.Errorf("identity: OIDC token has no %q claim", v.cfg.ColoniesClaim)
	}
	var names []string
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		names = []string{one}
	} else if err := json.Unmarshal(raw, &names); err != nil {
		return "", fmt.Errorf("identity: OIDC claim %q must be a string or a list of strings", v.cfg.ColoniesClaim)
	}
	if len(names) != 1 {
		return "", fmt.Errorf("identity: OIDC claim %q must name exactly one Colony or %q, not %d", v.cfg.ColoniesClaim, AllColonies, len(names))
	}
	if names[0] == AllColonies {
		return "", nil
	}
	if !dnsName.MatchString(names[0]) || len(names[0]) > 253 {
		return "", fmt.Errorf("identity: OIDC claim %q names an invalid Colony", v.cfg.ColoniesClaim)
	}
	return names[0], nil
}

// Verifiers accepts the Keeper's own tokens and, when oidc is set, OIDC
// tokens. A token is routed by its form: a PASETO goes only to keeper, a
// JWT only to oidc, so neither verifier sees the other's tokens.
type Verifiers struct {
	Keeper *TokenVerifier
	OIDC   *OIDCVerifier
}

// Verify implements Verifier.
func (v Verifiers) Verify(ctx context.Context, token string) (Principal, error) {
	if v.OIDC != nil && !strings.HasPrefix(token, "v4.") && strings.Count(token, ".") == 2 {
		return v.OIDC.Verify(ctx, token)
	}
	return v.Keeper.Verify(ctx, token)
}

// PublicKeys publishes the Keeper's keys, as TokenVerifier does.
func (v Verifiers) PublicKeys() []PublicKey { return v.Keeper.PublicKeys() }

var (
	_ Verifier = (*OIDCVerifier)(nil)
	_ Verifier = Verifiers{}
)
