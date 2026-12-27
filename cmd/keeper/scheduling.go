package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/broker/mcpclient"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/localdocker"
	"github.com/vibed-project/hiveD/internal/executor/vibed"
	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/spiffe"
	"github.com/vibed-project/hiveD/internal/store"
	"github.com/vibed-project/hiveD/internal/version"
)

const (
	executorLocalDocker = "local-docker"
	executorVibed       = vibed.Name
)

// schedulingPlan is a validated request to run Cells.
type schedulingPlan struct {
	executor string
	// engine configures local-docker, vibed the vibeD Executor: only the
	// one named by executor is set.
	engine localdocker.Config
	vibed  vibed.Config
	issuer *identity.Issuer
	// memory is nil when no mindD is configured.
	memory *memoryPlan
	// models is nil when no model provider is configured.
	models *modelPlan
	// cellURL is how a Cell reaches the Keeper.
	cellURL string
	// tools configures the Tool Broker, which runs whenever Cells do.
	tools toolPlan
	// spiffe is the Keeper's SVID, when SPIFFE is on; nil otherwise.
	spiffe *spiffe.Identity
	// authorizer narrows the Broker's and the Gateway's decisions with a
	// PDP; nil means the Policies alone.
	authorizer authz.Authorizer
}

type toolPlan struct {
	endpoints   broker.Allowlist
	credentials broker.Credentials
	timeout     time.Duration
	retention   time.Duration
}

func toolsConfigured(cfg config.Config) bool {
	return len(cfg.ToolEndpoints) > 0 || cfg.ToolCallTimeout != 0 || cfg.ToolCallRetention != 0 || cfg.ToolCredentialsFile != ""
}

func planTools(cfg config.Config) (toolPlan, error) {
	endpoints, err := broker.ParseAllowlist(cfg.ToolEndpoints)
	if err != nil {
		return toolPlan{}, fmt.Errorf("HIVED_TOOL_ENDPOINTS: %w", err)
	}
	var credentials broker.Credentials
	if cfg.ToolCredentialsFile != "" {
		if credentials, err = broker.LoadCredentials(cfg.ToolCredentialsFile); err != nil {
			return toolPlan{}, fmt.Errorf("HIVED_TOOL_CREDENTIALS_FILE: %w", err)
		}
	}
	retention := cfg.ToolCallRetention
	if retention == 0 {
		retention = config.DefaultToolCallRetention
	}
	return toolPlan{endpoints: endpoints, credentials: credentials, timeout: cfg.ToolCallTimeout, retention: retention}, nil
}

// toolBroker builds the Tool Broker this plan serves.
func (p *schedulingPlan) toolBroker(rs store.ResourceStore, calls broker.CallStore, es store.EventStore, logger *slog.Logger) *broker.Broker {
	if len(p.tools.endpoints.Entries()) == 0 {
		logger.Warn("no tool endpoints allowed: set HIVED_TOOL_ENDPOINTS for Runs to use MCP tools")
	}
	if audiences, secrets := p.tools.credentials.Summary(); len(audiences)+len(secrets) > 0 {
		logger.Info("tool credentials loaded", "audiences", audiences, "secrets", secrets)
	}
	return broker.New(broker.Config{
		Endpoints: p.tools.endpoints, Credentials: p.tools.credentials, Issuer: p.issuer, CallTimeout: p.tools.timeout,
		Authorizer: p.authorizer,
	}, rs, calls, es, p.mcpClient(), logger)
}

func (p *schedulingPlan) mcpClient() *mcpclient.Client {
	c := mcpclient.New(version.Version)
	if p.spiffe != nil {
		c.WrapTransport(p.spiffe.RoundTripper)
	}
	return c
}

type modelPlan struct {
	config gateway.Config
}

// providers lists the configured provider names, or nil without any.
func (p *schedulingPlan) providers() []string {
	if p.models == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(p.models.config.Providers))
}

const fakeProvider = "fake"

func modelsConfigured(cfg config.Config) bool {
	return cfg.ModelBaseURL != "" || cfg.ModelProvider != "" || cfg.ModelAPIKeyFile != "" || cfg.ModelAuth == "routed" ||
		cfg.ModelMaxTokensField != "" || cfg.ModelFake || cfg.ModelFakeScript != ""
}

// planModels returns nil when no HIVED_MODEL_* variable is set.
func planModels(cfg config.Config) (*modelPlan, error) {
	if !modelsConfigured(cfg) {
		return nil, nil
	}
	out := &modelPlan{config: gateway.Config{Providers: map[string]gateway.Provider{}, MaxTokensField: cfg.ModelMaxTokensField}}
	switch cfg.ModelMaxTokensField {
	case "", "max_tokens", "max_completion_tokens":
	default:
		return nil, errors.New("HIVED_MODEL_MAX_TOKENS_FIELD must be max_tokens or max_completion_tokens")
	}
	if cfg.ModelFakeScript != "" && !cfg.ModelFake {
		return nil, errors.New("HIVED_MODEL_FAKE_SCRIPT needs HIVED_MODEL_FAKE=true")
	}
	if cfg.ModelFake {
		fake := &gateway.Fake{}
		if cfg.ModelFakeScript != "" {
			var err error
			if fake, err = gateway.LoadFakeScript(cfg.ModelFakeScript); err != nil {
				return nil, fmt.Errorf("HIVED_MODEL_FAKE_SCRIPT: %w", err)
			}
		}
		out.config.Providers[fakeProvider] = fake
	}
	if cfg.ModelBaseURL == "" {
		if cfg.ModelProvider != "" || cfg.ModelAPIKeyFile != "" || cfg.ModelAuth == "routed" {
			return nil, errors.New("HIVED_MODEL_PROVIDER, HIVED_MODEL_API_KEY_FILE and HIVED_MODEL_AUTH=routed need HIVED_MODEL_BASE_URL")
		}
		if len(out.config.Providers) == 0 {
			return nil, errors.New("no model provider: set HIVED_MODEL_BASE_URL or HIVED_MODEL_FAKE=true")
		}
		return out, nil
	}
	name := cfg.ModelProvider
	if name == "" {
		name = "openai"
	}
	if name == fakeProvider {
		return nil, errors.New(`HIVED_MODEL_PROVIDER cannot be "fake", which names the built-in fake provider`)
	}
	var key string
	if cfg.ModelAuth == "routed" && cfg.ModelAPIKeyFile != "" {
		return nil, errors.New("HIVED_MODEL_AUTH=routed sends routeD a Run token: unset HIVED_MODEL_API_KEY_FILE and give routeD the provider's key (--upstream-authorization-file)")
	}
	if cfg.ModelAPIKeyFile != "" {
		b, err := os.ReadFile(cfg.ModelAPIKeyFile) //nolint:gosec // path is the operator's own configuration
		if err != nil {
			return nil, fmt.Errorf("HIVED_MODEL_API_KEY_FILE: %w", err)
		}
		if key = strings.TrimSpace(string(b)); key == "" {
			return nil, errors.New("HIVED_MODEL_API_KEY_FILE is empty")
		}
	}
	provider, err := gateway.NewOpenAI(cfg.ModelBaseURL, key)
	if err != nil {
		return nil, fmt.Errorf("HIVED_MODEL_BASE_URL: %w", err)
	}
	out.config.Providers[name] = provider
	if cfg.ModelAuth == "routed" {
		out.config.RunTokens = map[string]string{name: identity.AudienceRouteD}
	}
	return out, nil
}

// modelGateway builds the Model Gateway this plan serves, or nil.
func (p *schedulingPlan) modelGateway(verifier identity.Verifier, rs store.ResourceStore, usage store.UsageStore,
	es store.EventStore, logger *slog.Logger,
) (http.Handler, error) {
	if p.models == nil {
		logger.Warn("no model provider configured: Drones get no Model Gateway")
		return nil, nil
	}
	cfg := p.models.config
	cfg.Events = es
	cfg.Issuer = p.issuer
	cfg.Authorizer = p.authorizer
	return gateway.New(cfg, verifier, rs, usage, logger)
}

type memoryPlan struct {
	layout memory.Layout
	issuer *identity.MemoryIssuer
}

func mindConfigured(cfg config.Config) bool {
	return cfg.MindEndpoint != "" || cfg.MindSigningKeyFile != "" || cfg.MindContainer != "" ||
		cfg.MindKVNamespace != "" || cfg.MindEpisodicNamespace != ""
}

// planMemory returns nil when no HIVED_MIND_* variable is set, and refuses a
// partial or unsafe setup. keeperKeys are the keys the Keeper itself trusts.
// The peer is set for local-docker only.
func planMemory(cfg config.Config, keeperKeys []identity.PublicKey) (*memoryPlan, *localdocker.Peer, error) {
	if !mindConfigured(cfg) {
		return nil, nil, nil
	}
	switch {
	case cfg.Executor == executorVibed && cfg.MindContainer != "":
		return nil, nil, errors.New("HIVED_MIND_CONTAINER is for local-docker: with vibed, HIVED_MIND_ENDPOINT names mindD's Service")
	case cfg.Executor == executorVibed && (cfg.MindEndpoint == "" || cfg.MindSigningKeyFile == ""):
		return nil, nil, errors.New("memory needs both HIVED_MIND_ENDPOINT and HIVED_MIND_SIGNING_KEY_FILE")
	case cfg.Executor != executorVibed && (cfg.MindEndpoint == "" || cfg.MindSigningKeyFile == "" || cfg.MindContainer == ""):
		return nil, nil, errors.New("memory needs all of HIVED_MIND_ENDPOINT, HIVED_MIND_SIGNING_KEY_FILE and HIVED_MIND_CONTAINER")
	}
	layout, err := memory.NewLayout(cfg.MindEndpoint, cfg.MindKVNamespace, cfg.MindEpisodicNamespace)
	if err != nil {
		return nil, nil, fmt.Errorf("HIVED_MIND_*: %w", err)
	}
	u, err := memory.ParseEndpoint(cfg.MindEndpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("HIVED_MIND_ENDPOINT: %w", err)
	}
	if layout, err = mindTrust(cfg, u.Scheme, layout); err != nil {
		return nil, nil, err
	}
	key, err := identity.LoadSigningKey(cfg.MindSigningKeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("HIVED_MIND_SIGNING_KEY_FILE: %w", err)
	}
	// mindD holds the public half. A key shared with the Keeper would tie the
	// two trust domains together (ADR-0002).
	for _, k := range keeperKeys {
		if k.ID == key.Public().ID {
			return nil, nil, errors.New("HIVED_MIND_SIGNING_KEY_FILE must be a different key from every key the Keeper trusts")
		}
	}
	plan := &memoryPlan{layout: layout, issuer: identity.NewMemoryIssuer(key)}
	if cfg.Executor == executorVibed {
		return plan, nil, nil
	}
	return plan, &localdocker.Peer{Container: cfg.MindContainer, Alias: u.Hostname()}, nil
}

// planScheduling returns nil when no Executor is configured. Otherwise it
// refuses any configuration under which running Cells would be unsafe or
// could not work.
func planScheduling(cfg config.Config) (*schedulingPlan, error) {
	switch cfg.Executor {
	case "":
		if mindConfigured(cfg) {
			return nil, errors.New("HIVED_MIND_* has no effect without HIVED_EXECUTOR")
		}
		if modelsConfigured(cfg) {
			return nil, errors.New("HIVED_MODEL_* has no effect without HIVED_EXECUTOR")
		}
		if toolsConfigured(cfg) {
			return nil, errors.New("HIVED_TOOL_* has no effect without HIVED_EXECUTOR")
		}
		return nil, nil
	case executorLocalDocker:
		if cfg.VibedURL != "" || cfg.VibedTokenFile != "" || cfg.VibedStopGrace != 0 || cfg.VibedAuth == "keeper" {
			return nil, errors.New("HIVED_VIBED_* has no effect with HIVED_EXECUTOR=local-docker")
		}
	case executorVibed:
		if cfg.KeeperContainer != "" || cfg.EngineAllowHostAccess {
			return nil, errors.New("HIVED_KEEPER_CONTAINER and HIVED_ENGINE_ALLOW_HOST_ACCESS are for local-docker, not vibed")
		}
	default:
		return nil, fmt.Errorf("HIVED_EXECUTOR: unknown executor %q (%q or %q)", cfg.Executor, executorLocalDocker, executorVibed)
	}
	// A Cell can reach the Keeper's API. With dev auth, any code in it could
	// use every RPC.
	if cfg.InsecureDevAuth {
		return nil, errors.New("HIVED_EXECUTOR cannot be combined with HIVED_INSECURE_DEV_AUTH: " +
			"code in a Cell can reach the Keeper and would get full access")
	}
	if cfg.SigningKeyFile == "" {
		return nil, errors.New("HIVED_EXECUTOR needs HIVED_SIGNING_KEY_FILE to issue Cell tokens")
	}
	if cfg.Executor == executorLocalDocker && cfg.KeeperContainer == "" {
		return nil, errors.New("HIVED_EXECUTOR needs HIVED_KEEPER_CONTAINER, the name of the Keeper's own container")
	}
	u, err := url.Parse(cfg.CellKeeperURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		example := "http://keeper:8080"
		if cfg.Executor == executorVibed {
			example = "http://hived-keeper.hived:8080"
		}
		return nil, fmt.Errorf("HIVED_EXECUTOR needs HIVED_CELL_KEEPER_URL, such as %s", example)
	}
	key, err := identity.LoadSigningKey(cfg.SigningKeyFile)
	if err != nil {
		return nil, err
	}
	keeperKeys := []identity.PublicKey{key.Public()}
	if cfg.TrustedKeysFile != "" {
		more, err := identity.LoadPublicKeys(cfg.TrustedKeysFile)
		if err != nil {
			return nil, err
		}
		keeperKeys = append(keeperKeys, more...)
	}
	mem, mindPeer, err := planMemory(cfg, keeperKeys)
	if err != nil {
		return nil, err
	}
	if mem != nil {
		if mu, _ := memory.ParseEndpoint(cfg.MindEndpoint); mu != nil && mu.Hostname() == u.Hostname() {
			return nil, errors.New("HIVED_MIND_ENDPOINT and HIVED_CELL_KEEPER_URL must use different host names")
		}
	}
	models, err := planModels(cfg)
	if err != nil {
		return nil, err
	}
	tools, err := planTools(cfg)
	if err != nil {
		return nil, err
	}
	plan := &schedulingPlan{
		executor: cfg.Executor,
		models:   models,
		tools:    tools,
		cellURL:  strings.TrimSuffix(cfg.CellKeeperURL, "/"),
		issuer:   identity.NewIssuer(cfg.HiveName, key),
		memory:   mem,
	}
	if cfg.Executor == executorVibed {
		if plan.vibed, err = planVibed(cfg, plan.issuer); err != nil {
			return nil, err
		}
		return plan, nil
	}
	peers := []localdocker.Peer{{Container: cfg.KeeperContainer, Alias: u.Hostname()}}
	if mindPeer != nil {
		peers = append(peers, *mindPeer)
	}
	plan.engine = localdocker.Config{
		Socket:          cfg.EngineSocket,
		HiveName:        cfg.HiveName,
		Peers:           peers,
		AllowHostAccess: cfg.EngineAllowHostAccess,
	}
	return plan, nil
}

// planVibed configures the vibeD Executor. A Cell reaches the Keeper and
// mindD as in-cluster Services, so their URLs must name Services.
func planVibed(cfg config.Config, issuer *identity.Issuer) (vibed.Config, error) {
	var none vibed.Config
	var token string
	var tokens vibed.TokenSource
	switch {
	case cfg.VibedURL == "":
		return none, errors.New("HIVED_EXECUTOR=vibed needs HIVED_VIBED_URL")
	case cfg.VibedAuth == "keeper" && cfg.VibedTokenFile != "":
		return none, errors.New("HIVED_VIBED_AUTH=keeper mints the Keeper's own tokens: unset HIVED_VIBED_TOKEN_FILE")
	case cfg.VibedAuth == "keeper":
		tokens = keeperTokens{issuer}
	case cfg.VibedTokenFile == "":
		return none, errors.New("HIVED_EXECUTOR=vibed needs HIVED_VIBED_TOKEN_FILE, or HIVED_VIBED_AUTH=keeper")
	default:
		b, err := os.ReadFile(cfg.VibedTokenFile) //nolint:gosec // path is the operator's own configuration
		if err != nil {
			return none, fmt.Errorf("HIVED_VIBED_TOKEN_FILE: %w", err)
		}
		if token = strings.TrimSpace(string(b)); token == "" {
			return none, errors.New("HIVED_VIBED_TOKEN_FILE is empty")
		}
	}
	keeper, err := vibed.ServiceFromURL(cfg.CellKeeperURL)
	if err != nil {
		return none, fmt.Errorf("HIVED_CELL_KEEPER_URL: %w", err)
	}
	services := []string{keeper}
	if cfg.MindEndpoint != "" {
		mind, err := vibed.ServiceFromURL(cfg.MindEndpoint)
		if err != nil {
			return none, fmt.Errorf("HIVED_MIND_ENDPOINT: %w", err)
		}
		services = append(services, mind)
	}
	return vibed.Config{
		URL: cfg.VibedURL, Token: token, Tokens: tokens, HiveName: cfg.HiveName,
		Services: services, StopGrace: cfg.VibedStopGrace,
	}, nil
}

// droneService builds the DroneService this plan serves.
func (p *schedulingPlan) droneService(s store.ResourceStore, logger *slog.Logger) *api.DroneHandler {
	h := api.NewDroneHandler(s, p.issuer, nil).WithToolBroker(p.cellURL)
	if p.models != nil {
		h.WithModelGateway(p.cellURL + gateway.BasePath)
	}
	if p.memory == nil {
		logger.Warn("no memory configured: Runs keep no checkpoint or transcript, and a lost Cell starts its Run again from the beginning")
		return h
	}
	return h.WithMemory(p.memory.issuer, p.memory.layout)
}

// connect reaches the engine and reports what it can enforce.
func (p *schedulingPlan) connect(ctx context.Context, logger *slog.Logger) (executor.Executor, error) {
	if p.executor == executorVibed {
		exec, err := vibed.New(ctx, p.vibed)
		if err != nil {
			return nil, err
		}
		logger.Info("running Cells as vibeD jobs", "vibed", p.vibed.URL, "services", p.vibed.Services, "microvm", exec.VMIsolation())
		if !exec.VMIsolation() {
			logger.Warn("vibeD runs jobs without a microVM: a Cell shares the node's kernel")
		}
		return exec, nil
	}
	exec, err := localdocker.New(ctx, p.engine)
	if err != nil {
		return nil, err
	}
	caps, err := exec.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	logger.Warn("running Cells with local-docker: the Keeper holds root-equivalent access to the engine host",
		"isolation", caps.Isolation)
	if caps.Isolation != executor.IsolationControlPlaneOnly {
		logger.Warn("INSECURE: Cells can reach services on the engine host")
	}
	return exec, nil
}

// vibedTokenTTL bounds the Keeper tokens minted for vibeD: one per request,
// so they need only outlive it.
const vibedTokenTTL = 5 * time.Minute

// keeperTokens mints the Keeper's tokens for vibeD (HIVED_VIBED_AUTH=keeper).
type keeperTokens struct{ issuer *identity.Issuer }

func (k keeperTokens) Create(spec executor.CellSpec) (string, error) {
	return k.issuer.RunFor(identity.RunGrant{
		Colony: spec.ID.Colony, Run: spec.ID.Run, Attempt: spec.ID.Attempt,
		Agent: spec.Agent, AgentVersion: spec.AgentVersion, OnBehalfOf: spec.OnBehalfOf,
		TTL: vibedTokenTTL,
	}, identity.AudienceVibeD)
}

func (k keeperTokens) Manage() (string, error) {
	return k.issuer.OperatorFor(identity.OperatorGrant{Subject: "keeper", AllColonies: true, TTL: vibedTokenTTL}, identity.AudienceVibeD)
}

// mindTrust sets how Cells check mindD's certificate: HIVED_MIND_CA_FILE
// and HIVED_MIND_SERVER_ID. A server ID without a CA file takes the
// Keeper's SPIFFE bundle, set once SPIFFE has started (useSPIFFE).
func mindTrust(cfg config.Config, scheme string, layout memory.Layout) (memory.Layout, error) {
	if cfg.MindCAFile == "" && cfg.MindServerID == "" {
		return layout, nil
	}
	if scheme != "https" {
		return layout, errors.New("HIVED_MIND_CA_FILE and HIVED_MIND_SERVER_ID need an https HIVED_MIND_ENDPOINT")
	}
	if cfg.MindServerID != "" {
		if _, err := spiffeid.FromString(cfg.MindServerID); err != nil {
			return layout, fmt.Errorf("HIVED_MIND_SERVER_ID: %w", err)
		}
		if cfg.MindCAFile == "" && cfg.SPIFFETrustDomain == "" {
			return layout, errors.New("HIVED_MIND_SERVER_ID needs HIVED_MIND_CA_FILE, or SPIFFE (HIVED_SPIFFE_TRUST_DOMAIN) for the Keeper's bundle")
		}
		layout.ServerID = cfg.MindServerID
	}
	if cfg.MindCAFile != "" {
		file := cfg.MindCAFile
		layout.CA = func() (string, error) { return readCA(file) }
		if _, err := readCA(file); err != nil {
			return layout, fmt.Errorf("HIVED_MIND_CA_FILE: %w", err)
		}
	}
	return layout, nil
}

// maxCABytes bounds HIVED_MIND_CA_FILE, which every Bootstrap carries.
const maxCABytes = 256 << 10

func readCA(file string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the operator's own configuration
	if err != nil {
		return "", err
	}
	if len(b) > maxCABytes {
		return "", fmt.Errorf("larger than %d bytes", maxCABytes)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(b) {
		return "", errors.New("holds no PEM certificate")
	}
	return string(b), nil
}
