package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"

	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/localdocker"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/store"
)

const executorLocalDocker = "local-docker"

// schedulingPlan is a validated request to run Cells.
type schedulingPlan struct {
	engine localdocker.Config
	issuer *identity.Issuer
	// memory is nil when no mindD is configured.
	memory *memoryPlan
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
	return &schedulingPlan{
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
	h := api.NewDroneHandler(s, p.issuer, nil)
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
