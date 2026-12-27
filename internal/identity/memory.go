package identity

import (
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"aidanwoods.dev/go-paseto"
)

// mindIssuer is the issuer mindD requires. It is not KeeperIssuer: these
// tokens are meant for mindD only, and are signed with a separate key so the
// Keeper never accepts one as its own (ADR-0002).
const mindIssuer = "mindd"

// MaxMemoryTTL bounds a mindD capability token.
const MaxMemoryTTL = MaxRunTTL

// MemoryGrant is what a Run may do in mindD.
type MemoryGrant struct {
	// Tenant is the Colony (ADR-0004).
	Tenant string
	Agent  string
	// Namespaces are exact "block/name" entries. Wildcards are refused, so a
	// token never covers a namespace nobody listed.
	Namespaces []string
	// Ops are exact "block.verb" entries.
	Ops []string
	// KeyPrefixes confines keys in some of the Namespaces to the given
	// prefixes: mindD's key_prefixes claim in its object form. Each entry
	// names one of Namespaces exactly. A namespace without an entry is not
	// confined. mindD releases up to v0.3.0 ignore the claim.
	KeyPrefixes map[string][]string
	TTL         time.Duration
}

// mindD's limits on key_prefixes.
const (
	maxPrefixPatterns = 32
	maxPrefixes       = 16
	maxPrefixBytes    = 256
)

// MemoryIssuer signs mindD capability tokens.
type MemoryIssuer struct {
	key SigningKey
	now func() time.Time
}

// NewMemoryIssuer returns an issuer using key, which must not be the key that
// signs the Keeper's own tokens.
func NewMemoryIssuer(key SigningKey) *MemoryIssuer {
	return &MemoryIssuer{key: key, now: time.Now}
}

// Issue signs a mindD capability token.
func (m *MemoryIssuer) Issue(g MemoryGrant) (string, error) {
	if err := g.validate(); err != nil {
		return "", err
	}
	now := m.now().UTC()
	tok := paseto.NewToken()
	tok.SetIssuer(mindIssuer)
	// The token contract's audience for mindD. mindD checks it when its
	// issuer config sets audience: mindd, and ignores it otherwise.
	tok.SetAudience(AudienceMindD)
	tok.SetIssuedAt(now)
	tok.SetNotBefore(now)
	tok.SetExpiration(now.Add(g.TTL))
	tok.SetJti(newTokenID())
	set := map[string]any{"tenant": g.Tenant, "namespaces": g.Namespaces, "ops": g.Ops}
	if len(g.KeyPrefixes) > 0 {
		set["key_prefixes"] = g.KeyPrefixes
	}
	if g.Agent != "" {
		tok.SetSubject(g.Agent)
		set["agent"] = g.Agent
	}
	for k, v := range set {
		if err := tok.Set(k, v); err != nil {
			return "", fmt.Errorf("identity: set mind claim %s: %w", k, err)
		}
	}
	return tok.V4Sign(m.key.secret, nil), nil
}

func (g MemoryGrant) validate() error {
	if g.Tenant == "" {
		return errors.New("identity: mind token needs a tenant")
	}
	if g.TTL <= 0 || g.TTL > MaxMemoryTTL {
		return fmt.Errorf("identity: mind token ttl must be positive and at most %s", MaxMemoryTTL)
	}
	if len(g.Namespaces) == 0 || len(g.Ops) == 0 {
		return errors.New("identity: mind token needs at least one namespace and one op")
	}
	for _, ns := range g.Namespaces {
		block, name, ok := strings.Cut(ns, "/")
		if !ok || block == "" || name == "" || strings.Contains(ns, "*") {
			return fmt.Errorf("identity: mind namespace %q must be an exact block/name", ns)
		}
	}
	for _, op := range g.Ops {
		// mindD lets a bare verb such as "put" match every block, and "*"
		// match everything, so require the block-qualified form.
		block, verb, ok := strings.Cut(op, ".")
		if !ok || block == "" || verb == "" || strings.Contains(op, "*") {
			return fmt.Errorf("identity: mind op %q must be an exact block.verb", op)
		}
		if block == "admin" {
			return fmt.Errorf("identity: mind op %q is not grantable to a Run", op)
		}
	}
	if len(g.KeyPrefixes) > maxPrefixPatterns {
		return fmt.Errorf("identity: mind token key prefixes cover more than %d namespaces", maxPrefixPatterns)
	}
	for ns, prefixes := range g.KeyPrefixes {
		if !slices.Contains(g.Namespaces, ns) {
			return fmt.Errorf("identity: mind key prefixes name %q, which is not one of the token's namespaces", ns)
		}
		// An empty list would be malformed to mindD, never "no confinement".
		if len(prefixes) == 0 || len(prefixes) > maxPrefixes {
			return fmt.Errorf("identity: mind key prefixes for %q must be 1 to %d prefixes", ns, maxPrefixes)
		}
		for _, p := range prefixes {
			if p == "" || len(p) > maxPrefixBytes {
				return fmt.Errorf("identity: mind key prefix for %q must be 1 to %d bytes", ns, maxPrefixBytes)
			}
		}
	}
	return nil
}

// newTokenID returns a random jti, for correlating log lines.
func newTokenID() string {
	return rand.Text()
}
