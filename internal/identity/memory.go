package identity

import (
	"crypto/rand"
	"errors"
	"fmt"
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
	TTL time.Duration
}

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
	tok.SetIssuedAt(now)
	tok.SetNotBefore(now)
	tok.SetExpiration(now.Add(g.TTL))
	tok.SetJti(newTokenID())
	set := map[string]any{"tenant": g.Tenant, "namespaces": g.Namespaces, "ops": g.Ops}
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
	return nil
}

// newTokenID returns a random jti, for correlating log lines.
func newTokenID() string {
	return rand.Text()
}
