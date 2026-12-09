//go:build !mutest

package db_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// The runtime wraps the pool in the slow query tracer, and the engine's
// querier offers core.IsolatedTxBeginner by asking that pool for
// BeginIsolated. A tracer without it made every caller that asks for READ
// COMMITTED start an ordinary transaction, which on MySQL is REPEATABLE READ,
// and nothing said so.
func TestSlowQueryTracer_BeginIsolatedStartsAtTheLevelAsked(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mysql") {
		t.Skip("CI_DIALECT != mysql; only MySQL defaults to another level")
	}
	ctx := context.Background()
	pool := db.NewSlowQueryTracer(testdb.MySQL(t), 50)
	if _, err := pool.Exec(ctx, `CREATE TABLE isolation_probe (id INT NOT NULL PRIMARY KEY) ENGINE=InnoDB`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS isolation_probe") })

	isolated, ok := any(pool).(interface {
		BeginIsolated(context.Context, sql.IsolationLevel) (*sql.Tx, error)
	})
	if !ok {
		t.Fatal("the slow query tracer offers no BeginIsolated, so the engine starts every transaction at the default level")
	}
	tx, err := isolated.BeginIsolated(ctx, sql.LevelReadCommitted)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck // nothing is kept

	if _, err := tx.ExecContext(ctx, "INSERT INTO isolation_probe (id) VALUES (1)"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var level string
	if err := tx.QueryRowContext(ctx,
		"SELECT isolation_level FROM performance_schema.events_transactions_current WHERE thread_id = PS_CURRENT_THREAD_ID()").Scan(&level); err != nil {
		t.Fatalf("read the transaction's level: %v", err)
	}
	if level != "READ COMMITTED" {
		t.Fatalf("the transaction runs at %s, want READ COMMITTED", level)
	}
}
