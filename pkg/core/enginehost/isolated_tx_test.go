//go:build !mutest

package enginehost

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/debug"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A caller asks the host's querier for a READ COMMITTED transaction through
// core.IsolatedTxBeginner, and every layer between that querier and the
// database has to pass the level on. The runtime wraps the pool in the slow
// query tracer, and a request traced for debugging wraps the querier again.
// Each wrapper once dropped the level and the transaction ran at REPEATABLE
// READ on MySQL, which a test of the bare pool could not see. This builds the
// host over the pool the way the runtime does and reads the level the
// transaction actually runs at.
func TestEngineQuerier_BeginIsolatedRunsAtTheLevelAsked(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mysql") {
		t.Skip("CI_DIALECT != mysql; only MySQL defaults to another level")
	}
	base := testdb.MySQL(t)
	pool := db.NewSlowQueryTracer(base, 50)
	h := NewHost(pool, base.SQLDB(), nil, nil, "test")
	ctx := context.Background()
	_, err := pool.Exec(ctx, `CREATE TABLE isolation_probe (id INT NOT NULL PRIMARY KEY) ENGINE=InnoDB`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS isolation_probe") })

	for name, reqCtx := range map[string]context.Context{
		"request":                 ctx,
		"request traced to debug": debug.WithTracer(ctx, debug.NewTracer("GET", "/probe")),
	} {
		t.Run(name, func(t *testing.T) {
			q := h.Querier(reqCtx)
			iso, ok := q.(core.IsolatedTxBeginner)
			require.True(t, ok, "the host's querier %T cannot start a transaction at a chosen level", q)
			tx, err := iso.BeginIsolated(reqCtx, core.IsolationReadCommitted)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(reqCtx) }()

			_, err = tx.Exec(reqCtx, "INSERT INTO isolation_probe (id) VALUES (1)")
			require.NoError(t, err)
			row, err := tx.QueryRow(reqCtx,
				"SELECT isolation_level FROM performance_schema.events_transactions_current WHERE thread_id = PS_CURRENT_THREAD_ID()")
			require.NoError(t, err)
			var level string
			require.NoError(t, row.Scan(&level))
			require.Equal(t, "READ COMMITTED", level, "the transaction runs at the default level")
		})
	}
}
