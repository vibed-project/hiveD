//go:build integration

package api

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/vibed-project/hiveD/internal/store"
)

// apiTestDatabase is created next to the configured one. The store package's
// integration tests truncate their database between cases and `go test`
// runs packages in parallel, so this suite must not share it.
const apiTestDatabase = "hived_api_test"

// TestColonyIsolation_PostgresStore runs the Colony isolation suite against
// PostgresStore. It follows the store package's integration pattern:
// HIVED_TEST_PG_DSN points at the server, and HIVED_REQUIRE_PG makes an
// unreachable one fail instead of skipping.
func TestColonyIsolation_PostgresStore(t *testing.T) {
	pool := setupPostgres(t)
	runColonyIsolationSuite(t, func(t *testing.T) (store.ResourceStore, store.EventStore) {
		if _, err := pool.Exec(context.Background(), `TRUNCATE resources, events`); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		s := store.NewPostgresStore(pool)
		return s, s
	})
}

func setupPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("HIVED_TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://hived:hived@localhost:5432/hived?sslmode=disable"
	}
	// CREATE DATABASE can wait behind the store package's suite, which runs
	// at the same time against the same server.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = admin.Close() }()
	if err := admin.PingContext(ctx); err != nil {
		if os.Getenv("HIVED_REQUIRE_PG") != "" {
			t.Fatalf("postgres required but not reachable: %v", err)
		}
		t.Skipf("postgres not reachable (run `make compose-up` first): %v", err)
	}
	var exists bool
	if err := admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, apiTestDatabase).Scan(&exists); err != nil {
		t.Fatalf("look up %s: %v", apiTestDatabase, err)
	}
	if !exists {
		if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+apiTestDatabase); err != nil {
			t.Fatalf("create %s: %v", apiTestDatabase, err)
		}
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse HIVED_TEST_PG_DSN: %v", err)
	}
	u.Path = "/" + apiTestDatabase
	testDSN := u.String()

	db, err := sql.Open("pgx", testDSN)
	if err != nil {
		t.Fatalf("sql.Open %s: %v", apiTestDatabase, err)
	}
	defer func() { _ = db.Close() }()
	if err := store.Migrate(db, "up"); err != nil {
		t.Fatalf("Migrate up: %v", err)
	}

	pool, err := pgxpool.New(context.Background(), testDSN)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
