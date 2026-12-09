package plugintest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A plugin that asks for READ COMMITTED through core.IsolatedTxBeginner gets
// it from the engine's querier, so the test host's querier has to give it too.
// Without it the plugin falls back to Begin, and on MySQL its tests run at
// REPEATABLE READ, a level production never runs that code at. This reads the
// level the transaction actually runs at.
func TestQuerier_BeginIsolatedRunsAtTheLevelAsked(t *testing.T) {
	host := MySQL(t)
	ctx := context.Background()
	q := host.Querier(ctx)
	_, err := q.Exec(ctx, `CREATE TABLE isolation_probe (id INT NOT NULL PRIMARY KEY) ENGINE=InnoDB`)
	require.NoError(t, err)

	iso, ok := q.(core.IsolatedTxBeginner)
	require.True(t, ok, "the test host's querier %T cannot start a transaction at a chosen level", q)
	tx, err := iso.BeginIsolated(ctx, core.IsolationReadCommitted)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, "INSERT INTO isolation_probe (id) VALUES ($1)", 1)
	require.NoError(t, err)
	row, err := tx.QueryRow(ctx,
		"SELECT isolation_level FROM performance_schema.events_transactions_current WHERE thread_id = PS_CURRENT_THREAD_ID()")
	require.NoError(t, err)
	var level string
	require.NoError(t, row.Scan(&level))
	require.Equal(t, "READ COMMITTED", level, "the transaction runs at the default level")
}
