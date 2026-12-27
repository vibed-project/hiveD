package broker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/runs"
)

// ToolTokenTTL is the lifetime of a Run token the Broker sends a tool server.
// It is minted for each request, so it only has to outlive the request and
// whatever the server does with it right away.
const ToolTokenTTL = 5 * time.Minute

// Credential is one header the Broker sets on every request to a tool server.
// Its value is a secret: it is never logged, recorded or returned, and its
// String, GoString and LogValue say only which header carries it.
type Credential struct {
	Header string
	Value  string
}

// IsZero reports whether there is no credential.
func (c Credential) IsZero() bool { return c == Credential{} }

func (c Credential) String() string {
	if c.IsZero() {
		return "none"
	}
	return c.Header + ": [redacted]"
}

// GoString implements fmt.GoStringer, so %#v redacts too.
func (c Credential) GoString() string { return c.String() }

// LogValue implements slog.LogValuer.
func (c Credential) LogValue() slog.Value { return slog.StringValue(c.String()) }

// RunTokenIssuer mints Run tokens for another audience. identity.Issuer
// implements it.
type RunTokenIssuer interface {
	RunFor(g identity.RunGrant, audience string) (string, error)
}

// serviceAudiences are the audiences a Tool may ask a Run token for besides
// its own. The Keeper's own, hived, is never sent to a tool server.
var serviceAudiences = []string{
	identity.AudienceRouteD, identity.AudienceVibeD, identity.AudienceStewarD, identity.AudienceMindD,
}

// ServiceAudience reports whether aud is a service a Tool may ask a Run token
// for.
func ServiceAudience(aud string) bool { return slices.Contains(serviceAudiences, aud) }

var secretName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ValidSecretName reports whether name may name a secret.
func ValidSecretName(name string) bool { return secretName.MatchString(name) }

var headerName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// reservedHeaders are set by the Broker or by HTTP itself, and a credential
// must not replace them.
var reservedHeaders = []string{
	"host", "content-length", "content-type", "content-encoding", "transfer-encoding", "connection",
	"accept", "cookie", "mcp-session-id", "mcp-protocol-version", "last-event-id", "upgrade", "te", "trailer",
}

// Credentials says which credentials the Broker may attach, and to which tool
// servers. Like the Allowlist it belongs to whoever runs the Keeper: a
// Colony's operators only pick from it in a Tool's spec.credential, so they
// can neither send a secret to a server of their choosing nor make the Keeper
// hand a token for mindD or StewarD to one.
type Credentials struct {
	// audiences maps a service audience to the servers that may get a Run
	// token for it.
	audiences map[string]Allowlist
	secrets   map[string]storedSecret
}

type storedSecret struct {
	header    string
	value     string
	endpoints Allowlist
	// colonies is empty for every Colony.
	colonies []string
}

// credentialsFile is the format of HIVED_TOOL_CREDENTIALS_FILE.
type credentialsFile struct {
	Audiences []struct {
		Audience  string   `json:"audience"`
		Endpoints []string `json:"endpoints"`
	} `json:"audiences"`
	Secrets []struct {
		Name      string   `json:"name"`
		File      string   `json:"file"`
		Header    string   `json:"header"`
		Scheme    *string  `json:"scheme"`
		Endpoints []string `json:"endpoints"`
		Colonies  []string `json:"colonies"`
	} `json:"secrets"`
}

// LoadCredentials reads a tool credentials file, YAML or JSON. Every secret's
// value is read from its own file, so the credentials file itself holds none.
func LoadCredentials(path string) (Credentials, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the operator's own configuration
	if err != nil {
		return Credentials{}, fmt.Errorf("broker: read tool credentials: %w", err)
	}
	return parseCredentials(raw, os.ReadFile)
}

func parseCredentials(raw []byte, readFile func(string) ([]byte, error)) (Credentials, error) {
	js, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return Credentials{}, fmt.Errorf("broker: tool credentials: %w", err)
	}
	var f credentialsFile
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return Credentials{}, fmt.Errorf("broker: tool credentials: %w", err)
	}
	c := Credentials{audiences: map[string]Allowlist{}, secrets: map[string]storedSecret{}}
	for _, a := range f.Audiences {
		if !ServiceAudience(a.Audience) {
			return Credentials{}, fmt.Errorf("broker: tool credentials: audience %q is not routed, vibed, steward or mindd", a.Audience)
		}
		if _, dup := c.audiences[a.Audience]; dup {
			return Credentials{}, fmt.Errorf("broker: tool credentials: audience %q is listed twice", a.Audience)
		}
		list, err := endpointsFor("audience "+a.Audience, a.Endpoints)
		if err != nil {
			return Credentials{}, err
		}
		c.audiences[a.Audience] = list
	}
	for _, s := range f.Secrets {
		if !ValidSecretName(s.Name) {
			return Credentials{}, fmt.Errorf("broker: tool credentials: secret name %q is invalid", s.Name)
		}
		if _, dup := c.secrets[s.Name]; dup {
			return Credentials{}, fmt.Errorf("broker: tool credentials: secret %q is listed twice", s.Name)
		}
		what := "secret " + s.Name
		header := s.Header
		if header == "" {
			header = "Authorization"
		}
		if !headerName.MatchString(header) || slices.Contains(reservedHeaders, strings.ToLower(header)) {
			return Credentials{}, fmt.Errorf("broker: tool credentials: %s: header %q cannot carry a credential", what, header)
		}
		scheme := ""
		if strings.EqualFold(header, "Authorization") {
			scheme = "Bearer"
		}
		if s.Scheme != nil {
			scheme = *s.Scheme
		}
		if strings.ContainsAny(scheme, " \t\r\n") {
			return Credentials{}, fmt.Errorf("broker: tool credentials: %s: scheme %q is invalid", what, scheme)
		}
		if s.File == "" {
			return Credentials{}, fmt.Errorf("broker: tool credentials: %s needs a file", what)
		}
		b, err := readFile(s.File)
		if err != nil {
			return Credentials{}, fmt.Errorf("broker: tool credentials: %s: %w", what, err)
		}
		value := strings.TrimSpace(string(b))
		if value == "" || strings.ContainsAny(value, "\r\n\x00") {
			return Credentials{}, fmt.Errorf("broker: tool credentials: %s: the file must hold one non-empty line", what)
		}
		if scheme != "" {
			value = scheme + " " + value
		}
		list, err := endpointsFor(what, s.Endpoints)
		if err != nil {
			return Credentials{}, err
		}
		for _, col := range s.Colonies {
			if !validColony(col) {
				return Credentials{}, fmt.Errorf("broker: tool credentials: %s: colony %q is invalid", what, col)
			}
		}
		c.secrets[s.Name] = storedSecret{header: header, value: value, endpoints: list, colonies: slices.Clone(s.Colonies)}
	}
	return c, nil
}

var colonyName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

func validColony(s string) bool { return len(s) <= 253 && colonyName.MatchString(s) }

func endpointsFor(what string, urls []string) (Allowlist, error) {
	if len(urls) == 0 {
		return Allowlist{}, fmt.Errorf("broker: tool credentials: %s needs at least one endpoint", what)
	}
	list, err := ParseAllowlist(urls)
	if err != nil {
		return Allowlist{}, fmt.Errorf("broker: tool credentials: %s: %w", what, err)
	}
	return list, nil
}

// Summary describes the file without any secret, for the Keeper's log.
func (c Credentials) Summary() (audiences, secrets []string) {
	for a := range c.audiences {
		audiences = append(audiences, a)
	}
	for s := range c.secrets {
		secrets = append(secrets, s)
	}
	slices.Sort(audiences)
	slices.Sort(secrets)
	return audiences, secrets
}

// errCredential is refused before anything is sent.
type errCredential struct{ msg string }

func (e errCredential) Error() string { return "broker: " + e.msg }

// checkCredential says whether this Keeper may send tool's credential to its
// endpoint, without minting anything. A Tool without one passes.
func (b *Broker) checkCredential(tool *v1alpha1.Tool) error {
	name, colony := tool.GetMetadata().GetName(), tool.GetMetadata().GetColony()
	endpoint := tool.GetSpec().GetEndpoint()
	switch k := tool.GetSpec().GetCredential().GetKind().(type) {
	case nil:
		return nil
	case *v1alpha1.ToolCredential_RunToken:
		if b.cfg.Issuer == nil {
			return errCredential{fmt.Sprintf("Tool %q asks for a Run token, which this Keeper cannot issue", name)}
		}
		aud := k.RunToken.GetAudience()
		if aud == "" {
			return nil
		}
		if list, ok := b.cfg.Credentials.audiences[aud]; !ok || !list.Allows(endpoint) {
			return errCredential{fmt.Sprintf("this Keeper does not send Run tokens for %q to the endpoint of Tool %q", aud, name)}
		}
		return nil
	case *v1alpha1.ToolCredential_Secret:
		s, ok := b.cfg.Credentials.secrets[k.Secret]
		if !ok {
			return errCredential{fmt.Sprintf("Tool %q names the secret %q, which this Keeper does not have", name, k.Secret)}
		}
		if !s.endpoints.Allows(endpoint) || (len(s.colonies) > 0 && !slices.Contains(s.colonies, colony)) {
			return errCredential{fmt.Sprintf("this Keeper does not send the secret %q to the endpoint of Tool %q", k.Secret, name)}
		}
		return nil
	default:
		return errCredential{fmt.Sprintf("Tool %q has a credential this Keeper does not know", name)}
	}
}

// credential returns what to send tool's server for a request of the Run. A
// Run token is minted now, for the attempt that asks, so it is fresh when
// a held call is sent long after it was made.
func (b *Broker) credential(p identity.Principal, r *runs.Run, tool *v1alpha1.Tool) (Credential, error) {
	if err := b.checkCredential(tool); err != nil {
		return Credential{}, err
	}
	switch k := tool.GetSpec().GetCredential().GetKind().(type) {
	case *v1alpha1.ToolCredential_RunToken:
		aud := k.RunToken.GetAudience()
		if aud == "" {
			aud = identity.ToolAudience(tool.GetMetadata().GetColony(), tool.GetMetadata().GetName())
		}
		token, err := b.cfg.Issuer.RunFor(identity.RunGrant{
			Colony: p.Colony, Run: p.Run, Attempt: p.Attempt,
			Agent: r.Spec.GetAgentRef(), AgentVersion: r.Status.GetAgentVersionRef(),
			Session: r.Spec.GetSessionRef(), ParentRun: r.Spec.GetParentRunRef(),
			OnBehalfOf: r.OnBehalfOf(), TTL: ToolTokenTTL,
		}, aud)
		if err != nil {
			return Credential{}, fmt.Errorf("mint a Run token for %q: %w", aud, err)
		}
		return Credential{Header: "Authorization", Value: "Bearer " + token}, nil
	case *v1alpha1.ToolCredential_Secret:
		s := b.cfg.Credentials.secrets[k.Secret]
		return Credential{Header: s.header, Value: s.value}, nil
	}
	return Credential{}, nil
}
