// Command hived-drone is the runtime inside a Cell. It fetches its Run from
// the Keeper, runs the default agent loop, and reports the outcome. The
// Keeper's Scheduler sets its environment (see internal/scheduler).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/drone"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Printf("hived-drone %s (commit %s, built %s)\n", version.Version, version.Commit, version.BuildDate)
		return
	}
	if err := run(); err != nil {
		slog.Error("hived-drone failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	keeperURL := os.Getenv(drone.EnvKeeperURL)
	bootstrap := os.Getenv(drone.EnvBootstrapToken)
	colony, name := os.Getenv(drone.EnvColony), os.Getenv(drone.EnvRun)
	attempt, err := strconv.ParseInt(os.Getenv(drone.EnvAttempt), 10, 32)
	if keeperURL == "" || bootstrap == "" || colony == "" || name == "" || err != nil || attempt < 1 {
		return errors.New("the Cell's environment is incomplete: " +
			"HIVED_KEEPER_URL, HIVED_BOOTSTRAP_TOKEN, HIVED_COLONY, HIVED_RUN and HIVED_ATTEMPT are required")
	}
	log := newLogger()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tokens := drone.NewTokens(bootstrap)
	opts := []connect.ClientOption{connect.WithInterceptors(tokens.Interceptor())}
	// No overall timeout: the Keeper's calls are short, and a model call can be
	// long. Each call is bounded by its context instead.
	httpClient := &http.Client{}
	modelClient := &http.Client{Timeout: 10 * time.Minute}

	d := drone.New(drone.Config{
		Colony: colony, Run: name, Attempt: int32(attempt),
		Keeper: v1alpha1connect.NewDroneServiceClient(httpClient, keeperURL, opts...),
		Tokens: tokens,
		Broker: func(url string) v1alpha1connect.ToolBrokerServiceClient {
			return v1alpha1connect.NewToolBrokerServiceClient(httpClient, url, opts...)
		},
		Model: func(m *v1alpha1.RunManifest) drone.Model {
			return &drone.GatewayModel{
				URL: m.GetModelGatewayUrl(), Model: m.GetAgentVersion().GetSpec().GetModel().GetName(),
				Bearer: tokens.Bearer, HTTP: modelClient,
			}
		},
		Memory: func(m *v1alpha1.RunManifest) (drone.Memory, error) { return runMemory(m, tokens.Memory) },
		Log: log,
	})
	outcome, err := d.Run(ctx)
	if err != nil {
		return err
	}
	log.Info("exiting", "outcome", outcome)
	return nil
}

// newLogger logs JSON to stderr, which is where the Executor reads a Cell's
// logs. HIVED_LOG_LEVEL may be debug, info, warn or error.
func newLogger() *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("HIVED_LOG_LEVEL"))); err != nil {
		level = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})).With("component", "drone")
}

// runMemory is the Run's memory: mindD as the manifest describes it, or none
// when the Keeper has no mindD and sends no memory config.
func runMemory(m *v1alpha1.RunManifest, token memory.TokenSource) (drone.Memory, error) {
	mc := m.GetMemory()
	if mc == nil {
		return drone.NoMemory{}, nil
	}
	c, err := memory.New(mc.GetEndpoint(), token, memory.TLS{CAPEM: mc.GetCaPem(), ServerID: mc.GetServerId()})
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	return drone.NewMindMemory(c, mc)
}
