package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/broker/mcpclient"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/localdocker"
	"github.com/vibed-project/hiveD/internal/gateway"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/store"
	"github.com/vibed-project/hiveD/internal/version"
)

const executorLocalDocker = "local-docker"

// schedulingPlan is a validated request to run Cells.
type schedulingPlan struct {
	engine localdocker.Config
	issuer *identity.Issuer
	// memory is nil when no mindD is configured.
	memory *memoryPlan
	// models is nil when no model provider is configured.
	models *modelPlan
	// cellURL is how a Cell reaches the Keeper.
	cellURL string
	// tools configures the Tool Broker, which runs whenever Cells do.
	tools toolPlan
}

type toolPlan struct {
	endpoints broker.Allowlist
	timeout   time.Duration
	retention time.Duration
}

func toolsConfigured(cfg config.Config) bool {
	return len(cfg.ToolEndpoints) > 0 || cfg.ToolCallTimeout != 0 || cfg.ToolCallRetention != 0
}

func planTools(cfg config.Config) (toolPlan, error) {
	endpoints, err := broker.ParseAllowlist(cfg.ToolEndpoints)
	if err != nil {
		return toolPlan{}, fmt.Errorf("HIVED_TOOL_ENDPOINTS: %w", err)
	}
	retention := cfg.ToolCallRetention
	if retention == 0 {
		retention = config.DefaultToolCallRetention
	}
	return toolPlan{endpoints: endpoints, timeout: cfg.ToolCallTimeout, retention: retention}, nil
}

// toolBroker builds the Tool Broker this plan serves.
func (p *schedulingPlan) toolBroker(rs store.ResourceStore, calls store.ToolCallStore, es store.EventStore, logger *slog.Logger) *broker.Broker {
	if len(p.tools.endpoints.Entries()) == 0 {
		logger.Warn("no tool endpoints allowed: set HIVED_TOOL_ENDPOINTS for Runs to use MCP tools")
	}
	return broker.New(broker.Config{Endpoints: p.tools.endpoints, CallTimeout: p.tools.timeout},
		rs, calls, es, mcpclient.New(version.Version), logger)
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
	return cfg.ModelBaseURL != "" || cfg.ModelProvider != "" || cfg.ModelAPIKeyFile != "" ||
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
		if cfg.ModelProvider != "" || cfg.ModelAPIKeyFile != "" {
			return nil, errors.New("HIVED_MODEL_PROVIDER and HIVED_MODEL_API_KEY_FILE need HIVED_MODEL_BASE_URL")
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
func planMemory(cfg config.Config, keeperKeys []identity.PublicKey) (*memoryPlan, *localdocker.Peer, error) {
	if !mindConfigured(cfg) {
		return nil, nil, nil
	}
	if cfg.MindEndpoint == "" || cfg.MindSigningKeyFile == "" || cfg.MindContainer == "" {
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
	return &memoryPlan{layout: layout, issuer: identity.NewMemoryIssuer(key)},
		&localdocker.Peer{Container: cfg.MindContainer, Alias: u.Hostname()}, nil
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
	default:
		return nil, fmt.Errorf("HIVED_EXECUTOR: unknown executor %q (only %q)", cfg.Executor, executorLocalDocker)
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
	if cfg.KeeperContainer == "" {
		return nil, errors.New("HIVED_EXECUTOR needs HIVED_KEEPER_CONTAINER, the name of the Keeper's own container")
	}
	u, err := url.Parse(cfg.CellKeeperURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("HIVED_EXECUTOR needs HIVED_CELL_KEEPER_URL, such as http://keeper:8080")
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
	peers := []localdocker.Peer{{Container: cfg.KeeperContainer, Alias: u.Hostname()}}
	if mindPeer != nil {
		if mindPeer.Alias == u.Hostname() {
			return nil, errors.New("HIVED_MIND_ENDPOINT and HIVED_CELL_KEEPER_URL must use different host names")
		}
		peers = append(peers, *mindPeer)
	}
	models, err := planModels(cfg)
	if err != nil {
		return nil, err
	}
	tools, err := planTools(cfg)
	if err != nil {
		return nil, err
	}
	return &schedulingPlan{
		models:  models,
		tools:   tools,
		cellURL: strings.TrimSuffix(cfg.CellKeeperURL, "/"),
		engine: localdocker.Config{
			Socket:          cfg.EngineSocket,
			HiveName:        cfg.HiveName,
			Peers:           peers,
			AllowHostAccess: cfg.EngineAllowHostAccess,
		},
		issuer: identity.NewIssuer(cfg.HiveName, key),
		memory: mem,
	}, nil
}

// droneService builds the DroneService this plan serves.
func (p *schedulingPlan) droneService(s store.ResourceStore, logger *slog.Logger) *api.DroneHandler {
	h := api.NewDroneHandler(s, p.issuer, nil).WithToolBroker(p.cellURL)
	if p.models != nil {
		h.WithModelGateway(p.cellURL + gateway.BasePath)
	}
	if p.memory == nil {
		logger.Warn("no memory configured: Drones get no mindD access and cannot resume from a checkpoint")
		return h
	}
	return h.WithMemory(p.memory.issuer, p.memory.layout)
}

// connect reaches the engine and reports what it can enforce.
func (p *schedulingPlan) connect(ctx context.Context, logger *slog.Logger) (executor.Executor, error) {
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
