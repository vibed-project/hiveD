package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"

	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/localdocker"
	"github.com/vibed-project/hiveD/internal/identity"
)

const executorLocalDocker = "local-docker"

// schedulingPlan is a validated request to run Cells.
type schedulingPlan struct {
	engine localdocker.Config
	issuer *identity.Issuer
}

// planScheduling returns nil when no Executor is configured. Otherwise it
// refuses any configuration under which running Cells would be unsafe or
// could not work.
func planScheduling(cfg config.Config) (*schedulingPlan, error) {
	switch cfg.Executor {
	case "":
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
	return &schedulingPlan{
		engine: localdocker.Config{
			Socket:          cfg.EngineSocket,
			HiveName:        cfg.HiveName,
			Peers:           []localdocker.Peer{{Container: cfg.KeeperContainer, Alias: u.Hostname()}},
			AllowHostAccess: cfg.EngineAllowHostAccess,
		},
		issuer: identity.NewIssuer(cfg.HiveName, key),
	}, nil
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
