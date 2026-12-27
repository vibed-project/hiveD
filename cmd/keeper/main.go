// Command hived-keeper is the control plane binary: serve runs the API
// server, migrate manages the Postgres schema, key and token manage
// authentication, version prints build info.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/obs"
	"github.com/vibed-project/hiveD/internal/scheduler"
	"github.com/vibed-project/hiveD/internal/store"
	"github.com/vibed-project/hiveD/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		fatalf("usage: hived-keeper <serve|migrate|key|token|version> ...")
	}

	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe()
	case "migrate":
		err = runMigrate(os.Args[2:])
	case "key":
		err = runKey(os.Args[2:], os.Stdout)
	case "token":
		err = runToken(os.Args[2:], os.Stdout)
	case "version":
		fmt.Printf("hived-keeper %s (commit %s, built %s)\n", version.Version, version.Commit, version.BuildDate)
	default:
		fatalf("unknown subcommand %q; usage: hived-keeper <serve|migrate|key|token|version> ...", os.Args[1])
	}
	if err != nil {
		fatalf("%v", err)
	}
}

func runServe() error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	logger := obs.NewLogger(cfg.LogFormat, cfg.LogLevel)

	// Before touching the database, so a misconfigured Keeper changes nothing.
	verifier, err := newVerifier(cfg, logger)
	if err != nil {
		return err
	}

	plan, err := planScheduling(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Before the Executor connects, so vibeD is reached with the SVID too.
	svid, err := startSPIFFE(ctx, cfg, logger)
	if err != nil {
		return err
	}
	if svid != nil {
		defer func() { _ = svid.Close() }()
		if plan != nil {
			plan.useSPIFFE(svid)
		}
	}
	az, err := newAuthorizer(cfg, svid, logger)
	if err != nil {
		return err
	}
	if az != nil {
		if plan == nil {
			logger.Warn("HIVED_PDP_URL is set, but this Keeper runs no Cells, so nothing asks the PDP")
		} else {
			plan.authorizer = az
		}
	}

	var cells executor.Executor
	if plan != nil {
		if cells, err = plan.connect(ctx, logger); err != nil {
			return err
		}
	}

	if cfg.AutoMigrate {
		db, err := sql.Open("pgx", cfg.PGDSN)
		if err != nil {
			return fmt.Errorf("open db for migrate: %w", err)
		}
		if err := store.Migrate(db, "up"); err != nil {
			_ = db.Close()
			return fmt.Errorf("auto-migrate: %w", err)
		}
		_ = db.Close()
		logger.Info("migrations applied")
	}

	pool, err := pgxpool.New(ctx, cfg.PGDSN)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pool.Close()

	resourceStore := store.NewPostgresStore(pool)
	ready := func(ctx context.Context) error { return pool.Ping(ctx) }

	var (
		sched   *scheduler.Scheduler
		options []api.Option
	)
	options = append(options, api.WithApprovals(resourceStore))
	if svid != nil {
		options = append(options, spiffeBundle(verifier, time.Now()))
	}
	if plan != nil {
		sched, err = scheduler.New(ctx, scheduler.Config{
			KeeperURL: cfg.CellKeeperURL, DefaultImage: cfg.DroneImage, ModelProviders: plan.providers(),
			CellRetention: cfg.CellRetention, Approvals: resourceStore,
		}, resourceStore, resourceStore, cells, plan.issuer, logger)
		if err != nil {
			return err
		}
		options = append(options, api.WithRunLogs(cells))
		options = append(options, api.WithDroneService(plan.droneService(resourceStore, logger)))
		options = append(options, api.WithToolBroker(plan.toolBroker(resourceStore, resourceStore, resourceStore, logger)))
		models, err := plan.modelGateway(verifier, resourceStore, resourceStore, resourceStore, logger)
		if err != nil {
			return err
		}
		if models != nil {
			options = append(options, api.WithModelGateway(models))
		}
	}

	if cfg.OIDCIssuer != "" {
		options = append(options, api.WithLogin(api.LoginInfo{
			Issuer: cfg.OIDCIssuer, ClientID: cfg.OIDCClientID, Audience: cfg.OIDCAudience, Scopes: cfg.OIDCScopes,
		}))
	}
	handler := api.NewHandler(resourceStore, resourceStore, verifier, logger, ready, options...)

	// connect-go serves gRPC, which needs HTTP/2. Enabling unencrypted HTTP/2
	// via Protocols (rather than the deprecated golang.org/x/net/http2/h2c
	// package) lets gRPC work without TLS in the compose dev stack.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	apiServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
	}
	metricsServer := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           obs.MetricsHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("api server listening", "addr", cfg.ListenAddr)
		if err := apiServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("api server: %w", err)
		}
	}()
	go func() {
		logger.Info("metrics server listening", "addr", cfg.MetricsAddr)
		if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("metrics server: %w", err)
		}
	}()

	// Stopped and waited for before the database pool closes. Cells keep
	// running; the next Keeper takes them over.
	if sched != nil {
		schedCtx, stopScheduler := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			sched.Run(schedCtx)
		}()
		defer func() {
			stopScheduler()
			<-done
		}()
	} else {
		logger.Info("no executor configured: Runs stay PENDING")
	}

	if plan != nil {
		purgeCtx, stopPurge := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			purgeToolCalls(purgeCtx, resourceStore, plan.tools.retention, time.Hour, logger)
		}()
		defer func() {
			stopPurge()
			<-done
		}()
	}

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = apiServer.Shutdown(shutdownCtx)
	_ = metricsServer.Shutdown(shutdownCtx)
	return nil
}

func runMigrate(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: hived-keeper migrate <up|down|status>")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	db, err := sql.Open("pgx", cfg.PGDSN)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()
	return store.Migrate(db, args[0])
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// purgeToolCalls deletes call records older than retention, now and then,
// until ctx ends. They hold tool arguments and results.
func purgeToolCalls(ctx context.Context, calls store.ToolCallStore, retention, every time.Duration, logger *slog.Logger) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		n, err := calls.PurgeToolCalls(ctx, time.Now().Add(-retention))
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			logger.Error("purge tool call records", "error", err)
		case n > 0:
			logger.Info("purged tool call records", "count", n, "older_than", retention.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
