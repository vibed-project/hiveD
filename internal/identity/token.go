package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aidanwoods.dev/go-paseto"
)

// KeeperIssuer is the iss claim of every token the Keeper itself verifies.
// mindD tokens use a different issuer and key; see MemoryIssuer.
const KeeperIssuer = "hived-keeper"

const (
	// DefaultOperatorTTL is the lifetime of an operator token unless the
	// issuer asks for another.
	DefaultOperatorTTL = 8 * time.Hour
	// MaxOperatorTTL bounds an operator token. There is no per-token
	// revocation, so this also bounds how long a leaked one stays usable
	// short of removing its signing key. Verification enforces it too.
	MaxOperatorTTL = 7 * 24 * time.Hour
	// MaxBootstrapTTL bounds how long an unused bootstrap token stays valid.
	MaxBootstrapTTL = 15 * time.Minute
	// MaxRunTTL bounds a Run token. Longer Runs get refreshed tokens.
	MaxRunTTL = 24 * time.Hour

	maxTokenBytes = 8 << 10
	// clockSkew is how far ahead of the verifier an issuer's clock may be
	// before a longest-lived operator token is refused.
	clockSkew = time.Minute
)

// claims are hiveD's custom PASETO claims.
type claims struct {
	Use          Kind   `json:"use"`
	Hive         string `json:"hive"`
	Colony       string `json:"colony,omitempty"`
	AllColonies  bool   `json:"allColonies,omitempty"`
	Agent        string `json:"agent,omitempty"`
	AgentVersion string `json:"agentVersion,omitempty"`
	Run          string `json:"run,omitempty"`
	Session      string `json:"session,omitempty"`
	ParentRun    string `json:"parentRun,omitempty"`
	Attempt      int32  `json:"attempt,omitempty"`
}

// validate checks that the claims are coherent for their kind. Issuing and
// verifying share it, so a token that could not have been issued is refused.
func (c claims) validate() error {
	if c.Hive == "" {
		return errors.New("identity: hive is required")
	}
	switch c.Use {
	case KindOperator:
		if (c.Colony == "") != c.AllColonies {
			return errors.New("identity: an operator token needs exactly one of a colony or all colonies")
		}
		if c.Run != "" || c.Attempt != 0 {
			return errors.New("identity: an operator token cannot name a run")
		}
	case KindBootstrap, KindRun:
		if c.AllColonies || c.Colony == "" || c.Run == "" || c.Attempt < 1 {
			return fmt.Errorf("identity: a %s token needs a colony, a run and an attempt of at least 1", c.Use)
		}
	default:
		return fmt.Errorf("identity: unknown token use %q", c.Use)
	}
	return nil
}

// Issuer signs the Keeper's own tokens.
type Issuer struct {
	hive string
	key  SigningKey
	now  func() time.Time
}

// NewIssuer returns an Issuer for the named hive.
func NewIssuer(hive string, key SigningKey) *Issuer {
	return &Issuer{hive: hive, key: key, now: time.Now}
}

// OperatorGrant describes an operator token. Exactly one of Colony and
// AllColonies must be set.
type OperatorGrant struct {
	Subject     string
	Colony      string
	AllColonies bool
	TTL         time.Duration
}

// Operator issues an operator token.
func (i *Issuer) Operator(g OperatorGrant) (string, error) {
	if g.TTL > MaxOperatorTTL {
		return "", fmt.Errorf("identity: operator ttl %s exceeds %s", g.TTL, MaxOperatorTTL)
	}
	return i.sign(g.Subject, g.TTL, claims{Use: KindOperator, Colony: g.Colony, AllColonies: g.AllColonies})
}

// RunGrant identifies one attempt of one Run.
type RunGrant struct {
	Colony       string
	Run          string
	Attempt      int32
	Agent        string
	AgentVersion string
	Session      string
	ParentRun    string
	TTL          time.Duration
}

func (g RunGrant) claims(use Kind) claims {
	return claims{
		Use: use, Colony: g.Colony, Run: g.Run, Attempt: g.Attempt,
		Agent: g.Agent, AgentVersion: g.AgentVersion, Session: g.Session, ParentRun: g.ParentRun,
	}
}

// Bootstrap issues the token an Executor injects into a new Cell. Single use
// per attempt is enforced by the Bootstrap handler, not by the token.
func (i *Issuer) Bootstrap(g RunGrant) (string, error) {
	if g.TTL > MaxBootstrapTTL {
		return "", fmt.Errorf("identity: bootstrap ttl %s exceeds %s", g.TTL, MaxBootstrapTTL)
	}
	return i.sign(g.Run, g.TTL, g.claims(KindBootstrap))
}

// Run issues a Run's identity token.
func (i *Issuer) Run(g RunGrant) (string, error) {
	if g.TTL > MaxRunTTL {
		return "", fmt.Errorf("identity: run ttl %s exceeds %s", g.TTL, MaxRunTTL)
	}
	return i.sign(g.Run, g.TTL, g.claims(KindRun))
}

func (i *Issuer) sign(subject string, ttl time.Duration, c claims) (string, error) {
	c.Hive = i.hive
	if err := c.validate(); err != nil {
		return "", err
	}
	if subject == "" {
		return "", errors.New("identity: subject is required")
	}
	if ttl <= 0 {
		return "", errors.New("identity: ttl must be positive")
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("identity: encode claims: %w", err)
	}
	footer, err := json.Marshal(tokenFooter{KeyID: i.key.Public().ID})
	if err != nil {
		return "", fmt.Errorf("identity: encode footer: %w", err)
	}
	tok, err := paseto.NewTokenFromClaimsJSON(raw, footer)
	if err != nil {
		return "", fmt.Errorf("identity: build token: %w", err)
	}
	now := i.now().UTC()
	tok.SetIssuer(KeeperIssuer)
	tok.SetSubject(subject)
	tok.SetIssuedAt(now)
	tok.SetNotBefore(now)
	tok.SetExpiration(now.Add(ttl))
	tok.SetJti(newTokenID())
	return tok.V4Sign(i.key.secret, nil), nil
}

// checkOperatorLifetime refuses an operator token issued for longer than
// MaxOperatorTTL, such as one from before the cap. The time left is checked as
// well, so that a later issue time cannot hide how long a token still works.
func checkOperatorLifetime(tok *paseto.Token, expires time.Time) error {
	issued, err := tok.GetIssuedAt()
	if err != nil {
		return errors.New("identity: operator token has no issue time")
	}
	if expires.Sub(issued) > MaxOperatorTTL || time.Until(expires) > MaxOperatorTTL+clockSkew {
		return fmt.Errorf("identity: operator token lifetime exceeds %s", MaxOperatorTTL)
	}
	return nil
}

type tokenFooter struct {
	KeyID string `json:"kid"`
}

// TokenVerifier verifies the Keeper's tokens against a set of trusted keys.
type TokenVerifier struct {
	hive string
	keys map[string]PublicKey
	list []PublicKey
}

// NewTokenVerifier trusts the given keys. During rotation it holds both the
// new key and the previous one until the old tokens have expired.
func NewTokenVerifier(hive string, keys ...PublicKey) (*TokenVerifier, error) {
	if hive == "" {
		return nil, errors.New("identity: hive is required")
	}
	if len(keys) == 0 {
		return nil, errors.New("identity: at least one trusted key is required")
	}
	v := &TokenVerifier{hive: hive, keys: make(map[string]PublicKey, len(keys))}
	for _, k := range keys {
		if _, dup := v.keys[k.ID]; dup {
			continue
		}
		v.keys[k.ID] = k
		v.list = append(v.list, k)
	}
	return v, nil
}

// PublicKeys returns the trusted keys, primary first.
func (v *TokenVerifier) PublicKeys() []PublicKey {
	return append([]PublicKey(nil), v.list...)
}

// Verify implements Verifier. Errors describe the failure for the Keeper's
// own logs; they never contain the token.
func (v *TokenVerifier) Verify(_ context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, errors.New("identity: no bearer token")
	}
	if len(token) > maxTokenBytes {
		return Principal{}, errors.New("identity: token too large")
	}
	parser := paseto.MakeParser([]paseto.Rule{
		paseto.NotExpired(),
		paseto.NotBeforeNbf(),
		paseto.IssuedBy(KeeperIssuer),
	})

	// The footer is only trusted to pick a key. The signature, which covers
	// the footer, is checked with that key below.
	rawFooter, err := parser.UnsafeParseFooter(paseto.V4Public, token)
	if err != nil {
		return Principal{}, errors.New("identity: malformed token")
	}
	var footer tokenFooter
	if err := json.Unmarshal(rawFooter, &footer); err != nil {
		return Principal{}, errors.New("identity: malformed token footer")
	}
	key, ok := v.keys[footer.KeyID]
	if !ok {
		return Principal{}, errors.New("identity: unknown signing key")
	}
	tok, err := parser.ParseV4Public(key.key, token, nil)
	if err != nil {
		return Principal{}, fmt.Errorf("identity: verify token: %w", err)
	}

	var c claims
	if err := json.Unmarshal(tok.ClaimsJSON(), &c); err != nil {
		return Principal{}, fmt.Errorf("identity: decode claims: %w", err)
	}
	if err := c.validate(); err != nil {
		return Principal{}, err
	}
	if c.Hive != v.hive {
		return Principal{}, errors.New("identity: token was issued for another hive")
	}
	subject, err := tok.GetSubject()
	if err != nil || subject == "" {
		return Principal{}, errors.New("identity: token has no subject")
	}
	expires, err := tok.GetExpiration()
	if err != nil {
		return Principal{}, errors.New("identity: token has no expiry")
	}
	if c.Use == KindOperator {
		if err := checkOperatorLifetime(tok, expires); err != nil {
			return Principal{}, err
		}
	}
	return Principal{Kind: c.Use, Subject: subject, Colony: c.Colony, Run: c.Run, Attempt: c.Attempt, ExpiresAt: expires}, nil
}

var _ Verifier = (*TokenVerifier)(nil)
