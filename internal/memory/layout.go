package memory

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
)

// Default namespace names. mindD does not create namespaces on demand: its
// operator declares them in its configuration.
const (
	DefaultKVNamespace       = "hived-state"
	DefaultEpisodicNamespace = "hived-transcripts"
)

// runOps are the operations a Run needs: read and write its working state,
// and append to and read back its transcript. mindD also accepts a bare verb
// or a wildcard, which would grant more, so each is spelled out.
var runOps = []string{"kv.get", "kv.put", "episodic.append", "episodic.range"}

var namespaceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Layout says where Runs keep their memory in mindD.
//
// The Colony is mindD's tenant. That separates Colonies only if mindD runs
// with tenant_isolation: true. Runs of one Colony share both namespaces; each
// Run's token confines it to its own keys and its own transcript session with
// mindD's key_prefixes claim, which mindD enforces after v0.3.0 (ADR-0004).
type Layout struct {
	// Endpoint is how a Cell reaches mindD.
	Endpoint          string
	KVNamespace       string
	EpisodicNamespace string
	// ServerID is the SPIFFE ID a Drone requires of mindD's certificate
	// instead of its host name. Empty checks the host name.
	ServerID string
	// CA returns the PEM certificates a Drone trusts for mindD instead of
	// the system roots, read when a Cell starts so a rotated bundle reaches
	// new Cells. Nil means the system roots.
	CA func() (string, error)
}

// NewLayout validates a Layout, filling in the default namespace names.
func NewLayout(endpoint, kvNamespace, episodicNamespace string) (Layout, error) {
	if _, err := ParseEndpoint(endpoint); err != nil {
		return Layout{}, err
	}
	l := Layout{Endpoint: endpoint, KVNamespace: kvNamespace, EpisodicNamespace: episodicNamespace}
	if l.KVNamespace == "" {
		l.KVNamespace = DefaultKVNamespace
	}
	if l.EpisodicNamespace == "" {
		l.EpisodicNamespace = DefaultEpisodicNamespace
	}
	for _, n := range []string{l.KVNamespace, l.EpisodicNamespace} {
		if !namespaceName.MatchString(n) {
			return Layout{}, fmt.Errorf("memory: namespace name %q must be letters, digits, '-' or '_'", n)
		}
	}
	return l, nil
}

// Grant is what a Run's capability token allows: its own keys, under
// Config's KeyPrefix, and its own transcript session, Config's SessionId.
// Episodic events are confined by session id, which is "run/<uid>" without
// the trailing slash; UIDs have a fixed length, so no other Run's session
// starts with it.
func (l Layout) Grant(colony, agent, runUID string, ttl time.Duration) identity.MemoryGrant {
	kv, episodic := "kv/"+l.KVNamespace, "episodic/"+l.EpisodicNamespace
	cfg := l.Config(runUID)
	return identity.MemoryGrant{
		Tenant:     colony,
		Agent:      agent,
		Namespaces: []string{kv, episodic},
		Ops:        slices.Clone(runOps),
		KeyPrefixes: map[string][]string{
			kv:       {cfg.KeyPrefix},
			episodic: {cfg.SessionId},
		},
		TTL: ttl,
	}
}

// Config tells a Drone where its Run's memory is. Every kv key and every
// episodic dedup_key must start with KeyPrefix, since mindD scopes both to the
// namespace, which the Colony's Runs share.
func (l Layout) Config(runUID string) *v1alpha1.MemoryConfig {
	return &v1alpha1.MemoryConfig{
		Endpoint:          l.Endpoint,
		KvNamespace:       l.KVNamespace,
		EpisodicNamespace: l.EpisodicNamespace,
		KeyPrefix:         "run/" + runUID + "/",
		SessionId:         "run/" + runUID,
		ServerId:          l.ServerID,
	}
}
