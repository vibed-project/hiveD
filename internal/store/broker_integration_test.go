//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/vibed-project/hiveD/internal/broker/brokertest"
	"github.com/vibed-project/hiveD/internal/store"
)

// The Tool Broker, end to end, on Postgres: call records, Events and
// resources all go through the real SQL. It lives in this package, and runs
// after the store tests, because those truncate the tables they share.
func TestPostgresToolBrokerEndToEnd(t *testing.T) {
	dsn := os.Getenv("HIVED_TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://hived:hived@localhost:5432/hived?sslmode=disable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		if os.Getenv("HIVED_REQUIRE_PG") != "" {
			t.Fatalf("postgres required but not reachable at %s: %v", dsn, err)
		}
		t.Skipf("postgres not reachable at %s: %v", dsn, err)
	}
	if err := store.Migrate(db, "up"); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	brokertest.RunEndToEnd(t, func(t *testing.T) brokertest.Backing {
		// Each check starts from empty tables, so Runs and records of an
		// earlier one are not in the way.
		if _, err := pool.Exec(context.Background(), `TRUNCATE resources, events, tool_calls, approvals`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(context.Background(), `UPDATE hived_resource_version_counter SET value = 0`); err != nil {
			t.Fatal(err)
		}
		return store.NewPostgresStore(pool)
	})
}
