// Package config holds the Keeper's environment-driven configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	PGDSN       string
	ListenAddr  string
	MetricsAddr string
	LogLevel    string
	LogFormat   string
	AutoMigrate bool

	// HiveName is written into every token and must match on verification, so
	// two installations that share a key still refuse each other's tokens.
	HiveName string
	// SigningKeyFile holds the Keeper's secret signing key (ADR-0002).
	SigningKeyFile string
	// TrustedKeysFile optionally lists further public keys to accept, one per
	// line, so tokens signed by a previous key survive a rotation.
	TrustedKeysFile string
	// InsecureDevAuth accepts every request without a token. Off by default.
	InsecureDevAuth bool
	// OIDCIssuer turns on operator sign-in with OIDC tokens from this issuer
	// (hiveD#74). Empty, the default, accepts only the Keeper's own tokens.
	OIDCIssuer string
	// OIDCAudience must be in an OIDC token's aud. Default OIDCClientID.
	OIDCAudience string
	// OIDCClientID is the public client `hived login` signs in as. The
	// Keeper only publishes it.
	OIDCClientID string
	// OIDCColoniesClaim names the claim that grants a Colony, or "*".
	OIDCColoniesClaim string
	// OIDCScopes are what `hived login` asks for, published with the client.
	OIDCScopes []string

	// SPIFFETrustDomain turns on SPIFFE workload identity (hiveD#75). Empty,
	// the default, keeps the Keeper's clients as they are.
	SPIFFETrustDomain string
	// SPIFFESocket is the Workload API address; empty means
	// SPIFFE_ENDPOINT_SOCKET.
	SPIFFESocket string
	// SPIFFEID is the SVID's expected ID; empty means
	// spiffe://<trust-domain>/hived/<hive>/keeper.
	SPIFFEID string
	// SPIFFEPeersFile lists the endpoints called over mTLS and the SPIFFE IDs
	// each may have.
	SPIFFEPeersFile string

	// PDPURL turns on a central PDP (hiveD#76), asked over the AuthZEN API
	// about each tool and model decision a Policy allows. Empty, the
	// default, decides with Policies alone and makes no network call.
	PDPURL string
	// PDPName names the PDP in Events, as pdp:<name>. Default: its host.
	PDPName string
	// PDPTokenFile holds a bearer token for the PDP, if it needs one.
	PDPTokenFile string
	// PDPTimeout bounds one PDP request; no answer in time denies.
	PDPTimeout time.Duration
	// PDPCacheTTL keeps a PDP decision this long. Zero keeps none.
	PDPCacheTTL time.Duration

	// Executor names the backend that runs Cells. Empty, the default, means
	// the Keeper schedules nothing. The others are "local-docker" and "vibed".
	Executor string
	// EngineSocket is the Docker or Podman socket local-docker uses. Access to
	// it is equivalent to root on the engine host.
	EngineSocket string
	// EngineAllowHostAccess accepts an engine on which Cells can reach
	// services on the engine host. Insecure and off by default.
	EngineAllowHostAccess bool
	// KeeperContainer is the name of the Keeper's own container, which is
	// connected to each Cell's network.
	KeeperContainer string
	// CellKeeperURL is how a Cell reaches the Keeper. Its host name is the
	// name the Keeper's container gets on Cell networks.
	CellKeeperURL string
	// DroneImage runs Agents whose AgentVersion names no image.
	DroneImage string

	// VibedURL is the vibeD API the vibed Executor uses, such as
	// https://vibed.example.com.
	VibedURL string
	// VibedTokenFile holds the bearer token the Keeper uses with vibeD. It is
	// read from a file so that it does not show up in the environment.
	VibedTokenFile string
	// VibedAuth is how the Keeper authenticates to vibeD: "token" (the
	// default) presents VibedTokenFile's token, "keeper" mints its own
	// Keeper tokens for vibeD instead (vibeD's auth.hived).
	VibedAuth string
	// VibedStopGrace is how long a Cell has between SIGTERM and SIGKILL. Zero,
	// when it is not set, takes the vibed Executor's default of 10s.
	VibedStopGrace time.Duration

	// MindEndpoint is how a Cell reaches mindD, such as http://mind:7777.
	// Empty means Runs get no memory.
	MindEndpoint string
	// MindSigningKeyFile holds the key that signs mindD tokens. mindD trusts
	// its public half. It must not be a key the Keeper itself trusts.
	MindSigningKeyFile string
	// MindContainer is the name of the mindD container, which is connected to
	// each Cell's network. Cells can reach every port it listens on.
	MindContainer string
	// MindKVNamespace and MindEpisodicNamespace name namespaces declared in
	// mindD's configuration. Empty takes hiveD's defaults.
	MindKVNamespace       string
	MindEpisodicNamespace string
	// MindCAFile holds PEM certificates Cells trust for an https
	// MindEndpoint instead of the system roots, such as mindD's SPIFFE trust
	// bundle. It is re-read for every new Cell.
	MindCAFile string
	// MindServerID is the SPIFFE ID Cells require of mindD's certificate
	// instead of its host name, for mindD's token-only port with SPIFFE.
	MindServerID string

	// ModelBaseURL is an OpenAI-compatible API the Model Gateway calls, such
	// as https://api.openai.com/v1. AgentVersions select it by ModelProvider.
	ModelBaseURL string
	// ModelProvider is the name of that API in spec.model.provider.
	ModelProvider string
	// ModelAPIKeyFile holds its API key. Empty means none is sent. The key is
	// read from a file so that it does not show up in the environment.
	ModelAPIKeyFile string
	// ModelAuth is what the Model Gateway presents to the provider: "key"
	// (the default) sends ModelAPIKeyFile's key, if any; "routed" sends a
	// Run token for routeD instead (routeD's run-token mode).
	ModelAuth string
	// ModelMaxTokensField is the field that caps a reply: "max_tokens" or
	// "max_completion_tokens".
	ModelMaxTokensField string
	// ModelFake enables the provider "fake", which calls no model.
	ModelFake bool
	// ModelFakeScript optionally scripts the fake provider's replies.
	ModelFakeScript string

	// ToolEndpoints lists the MCP servers the Tool Broker may contact: URLs
	// such as http://tools:9000/mcp. A Tool whose endpoint is not inside one
	// of them is never contacted. Empty allows none.
	ToolEndpoints []string
	// ToolCredentialsFile says which credentials Tools may ask the Broker to
	// attach, and to which servers (HIVED_TOOL_CREDENTIALS_FILE). Empty
	// allows only Run tokens for a Tool's own audience.
	ToolCredentialsFile string
	// ToolCallTimeout bounds one tool call. Zero takes the Broker's default.
	ToolCallTimeout time.Duration
	// ToolCallRetention is how long call records, which hold tool arguments
	// and results, are kept. Zero takes the default of 30 days.
	ToolCallRetention time.Duration

	// CellRetention is how long the stopped Cells of a finished Run, and so
	// their logs, are kept after the Run ends. Zero, the default, removes
	// them as soon as they have stopped.
	CellRetention time.Duration
}

// DefaultToolCallRetention is how long call records are kept unless
// HIVED_TOOL_CALL_RETENTION says otherwise.
const DefaultToolCallRetention = 30 * 24 * time.Hour

// FromEnv reads HIVED_* environment variables, applying the defaults
// documented in README.md / CONTRIBUTING.md.
func FromEnv() (Config, error) {
	c := Config{
		PGDSN:       getenv("HIVED_PG_DSN", "postgres://hived:hived@localhost:5432/hived?sslmode=disable"),
		ListenAddr:  getenv("HIVED_LISTEN_ADDR", ":8080"),
		MetricsAddr: getenv("HIVED_METRICS_ADDR", ":9090"),
		LogLevel:    getenv("HIVED_LOG_LEVEL", "info"),
		LogFormat:   getenv("HIVED_LOG_FORMAT", "json"),
		AutoMigrate: true,

		HiveName:        getenv("HIVED_HIVE_NAME", "default"),
		SigningKeyFile:  os.Getenv("HIVED_SIGNING_KEY_FILE"),
		TrustedKeysFile: os.Getenv("HIVED_TRUSTED_KEYS_FILE"),

		OIDCIssuer:        os.Getenv("HIVED_OIDC_ISSUER"),
		OIDCClientID:      os.Getenv("HIVED_OIDC_CLIENT_ID"),
		OIDCAudience:      os.Getenv("HIVED_OIDC_AUDIENCE"),
		OIDCColoniesClaim: getenv("HIVED_OIDC_COLONIES_CLAIM", "hived_colonies"),
		OIDCScopes:        splitList(getenv("HIVED_OIDC_SCOPES", "openid,profile,offline_access")),

		SPIFFETrustDomain: os.Getenv("HIVED_SPIFFE_TRUST_DOMAIN"),
		SPIFFESocket:      os.Getenv("HIVED_SPIFFE_SOCKET"),
		SPIFFEID:          os.Getenv("HIVED_SPIFFE_ID"),
		SPIFFEPeersFile:   os.Getenv("HIVED_SPIFFE_PEERS_FILE"),

		PDPURL:       os.Getenv("HIVED_PDP_URL"),
		PDPName:      os.Getenv("HIVED_PDP_NAME"),
		PDPTokenFile: os.Getenv("HIVED_PDP_TOKEN_FILE"),
		PDPTimeout:   2 * time.Second,

		Executor:        os.Getenv("HIVED_EXECUTOR"),
		EngineSocket:    getenv("HIVED_ENGINE_SOCKET", "/var/run/docker.sock"),
		KeeperContainer: os.Getenv("HIVED_KEEPER_CONTAINER"),
		CellKeeperURL:   os.Getenv("HIVED_CELL_KEEPER_URL"),
		DroneImage:      os.Getenv("HIVED_DRONE_IMAGE"),

		VibedURL:       os.Getenv("HIVED_VIBED_URL"),
		VibedTokenFile: os.Getenv("HIVED_VIBED_TOKEN_FILE"),
		VibedAuth:      os.Getenv("HIVED_VIBED_AUTH"),

		MindEndpoint:          os.Getenv("HIVED_MIND_ENDPOINT"),
		MindSigningKeyFile:    os.Getenv("HIVED_MIND_SIGNING_KEY_FILE"),
		MindContainer:         os.Getenv("HIVED_MIND_CONTAINER"),
		MindKVNamespace:       os.Getenv("HIVED_MIND_KV_NAMESPACE"),
		MindCAFile:            os.Getenv("HIVED_MIND_CA_FILE"),
		MindServerID:          os.Getenv("HIVED_MIND_SERVER_ID"),
		MindEpisodicNamespace: os.Getenv("HIVED_MIND_EPISODIC_NAMESPACE"),

		ModelBaseURL:        os.Getenv("HIVED_MODEL_BASE_URL"),
		ModelProvider:       os.Getenv("HIVED_MODEL_PROVIDER"),
		ModelAPIKeyFile:     os.Getenv("HIVED_MODEL_API_KEY_FILE"),
		ModelAuth:           os.Getenv("HIVED_MODEL_AUTH"),
		ModelMaxTokensField: os.Getenv("HIVED_MODEL_MAX_TOKENS_FIELD"),
		ModelFakeScript:     os.Getenv("HIVED_MODEL_FAKE_SCRIPT"),
		ToolCredentialsFile: os.Getenv("HIVED_TOOL_CREDENTIALS_FILE"),
	}
	for _, e := range strings.Split(os.Getenv("HIVED_TOOL_ENDPOINTS"), ",") {
		if e = strings.TrimSpace(e); e != "" {
			c.ToolEndpoints = append(c.ToolEndpoints, e)
		}
	}
	for name, dst := range map[string]*time.Duration{
		"HIVED_TOOL_CALL_TIMEOUT":   &c.ToolCallTimeout,
		"HIVED_TOOL_CALL_RETENTION": &c.ToolCallRetention,
		"HIVED_PDP_TIMEOUT":         &c.PDPTimeout,
	} {
		if v := os.Getenv(name); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return Config{}, fmt.Errorf("config: %s must be a positive duration such as 90s or 720h", name)
			}
			*dst = d
		}
	}
	switch c.ModelAuth {
	case "":
		c.ModelAuth = "key"
	case "key", "routed":
	default:
		return Config{}, errors.New("config: HIVED_MODEL_AUTH must be key or routed")
	}
	switch c.VibedAuth {
	case "":
		c.VibedAuth = "token"
	case "token", "keeper":
	default:
		return Config{}, errors.New("config: HIVED_VIBED_AUTH must be token or keeper")
	}
	if v := os.Getenv("HIVED_VIBED_STOP_GRACE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > 5*time.Minute {
			return Config{}, errors.New("config: HIVED_VIBED_STOP_GRACE must be a positive duration of at most 5m, such as 10s")
		}
		c.VibedStopGrace = d
	}
	if v := os.Getenv("HIVED_CELL_RETENTION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Config{}, errors.New("config: HIVED_CELL_RETENTION must be a duration such as 0s, 10m or 24h")
		}
		c.CellRetention = d
	}
	if v := os.Getenv("HIVED_MODEL_FAKE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: HIVED_MODEL_FAKE: %w", err)
		}
		c.ModelFake = b
	}
	if v := os.Getenv("HIVED_ENGINE_ALLOW_HOST_ACCESS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: HIVED_ENGINE_ALLOW_HOST_ACCESS: %w", err)
		}
		c.EngineAllowHostAccess = b
	}
	if v := os.Getenv("HIVED_INSECURE_DEV_AUTH"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: HIVED_INSECURE_DEV_AUTH: %w", err)
		}
		c.InsecureDevAuth = b
	}
	if c.OIDCAudience == "" {
		c.OIDCAudience = c.OIDCClientID
	}
	if c.OIDCIssuer != "" && c.OIDCAudience == "" {
		return Config{}, fmt.Errorf("config: HIVED_OIDC_ISSUER needs HIVED_OIDC_CLIENT_ID or HIVED_OIDC_AUDIENCE")
	}
	if v := os.Getenv("HIVED_PDP_CACHE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("config: HIVED_PDP_CACHE_TTL must be a duration such as 30s, or 0")
		}
		c.PDPCacheTTL = d
	}
	if c.PDPURL == "" && (c.PDPName != "" || c.PDPTokenFile != "" || os.Getenv("HIVED_PDP_CACHE_TTL") != "") {
		return Config{}, fmt.Errorf("config: HIVED_PDP_NAME, HIVED_PDP_TOKEN_FILE and HIVED_PDP_CACHE_TTL need HIVED_PDP_URL")
	}
	if c.SPIFFETrustDomain == "" && (c.SPIFFESocket != "" || c.SPIFFEID != "" || c.SPIFFEPeersFile != "") {
		return Config{}, fmt.Errorf("config: HIVED_SPIFFE_SOCKET, HIVED_SPIFFE_ID and HIVED_SPIFFE_PEERS_FILE need HIVED_SPIFFE_TRUST_DOMAIN")
	}
	if v := os.Getenv("HIVED_AUTO_MIGRATE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: HIVED_AUTO_MIGRATE: %w", err)
		}
		c.AutoMigrate = b
	}
	return c, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// splitList splits a comma-separated list, dropping blanks.
func splitList(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
