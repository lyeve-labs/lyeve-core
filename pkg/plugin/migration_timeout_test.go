package plugin

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// shortTimeoutPool opens a pool the way the engine opens its own, with a
// one second statement timeout a test can outlast. params joins the DSN.
func shortTimeoutPool(t *testing.T, params string) *sql.DB {
	t.Helper()
	if !testdb.ShouldTest("postgres") {
		t.Skip("postgres not in CI_DIALECT")
	}
	_, dsn := testdb.PostgresWithDSN(t)
	pool, err := db.ConnectWithOptions(context.Background(), dsn+params, db.ConnectOptions{
		MaxConns: 3, StatementTimeout: time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return pool.SQLDB()
}

func TestPluginMigrate_ScriptOutlastsThePoolStatementTimeout(t *testing.T) {
	pool := shortTimeoutPool(t, "")
	ctx := context.Background()
	fsys := scriptFS("postgres", map[string]string{
		"001_slow": "SELECT pg_sleep(2); CREATE TABLE slow_build (id INT PRIMARY KEY);",
	})

	require.NoError(t, PluginMigrate(ctx, pool, "postgres", fsys, "slow_build_migrations"))

	applied, err := PluginAppliedVersions(ctx, pool, "slow_build_migrations")
	require.NoError(t, err)
	assert.True(t, applied["001_slow"])

	// Every connection the pool holds is checked out at once, so the one the
	// migration ran on is among them.
	for range pool.Stats().OpenConnections {
		conn, err := pool.Conn(ctx)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		var statement, lock string
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT current_setting('statement_timeout'), current_setting('lock_timeout')").Scan(&statement, &lock))
		assert.Equal(t, "1s", statement, "the pool's connections keep their limit after a migration")
		assert.Equal(t, "0", lock)
	}
}

func TestPluginMigrate_LockWaitStopsAtThePoolStatementTimeout(t *testing.T) {
	pool := shortTimeoutPool(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := pool.ExecContext(ctx, "CREATE TABLE lock_wait_target (id INT PRIMARY KEY)")
	require.NoError(t, err)
	holder, err := pool.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	_, err = holder.ExecContext(ctx, "LOCK TABLE lock_wait_target IN ACCESS SHARE MODE")
	require.NoError(t, err)

	fsys := scriptFS("postgres", map[string]string{
		"001_alter": "ALTER TABLE lock_wait_target ADD COLUMN note TEXT;",
	})
	start := time.Now()
	err = PluginMigrate(ctx, pool, "postgres", fsys, "lock_wait_migrations")

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "55P03", pgErr.Code, "the wait has to end as a lock timeout: %v", err)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestPluginMigrate_KeepsALockTimeoutTheSessionAlreadyHas(t *testing.T) {
	pool := shortTimeoutPool(t, "&lock_timeout=300")
	ctx := context.Background()
	fsys := scriptFS("postgres", map[string]string{
		"001_read": "CREATE TABLE lock_bound AS SELECT current_setting('lock_timeout') AS bound;",
	})

	require.NoError(t, PluginMigrate(ctx, pool, "postgres", fsys, "lock_bound_migrations"))

	var bound string
	require.NoError(t, pool.QueryRowContext(ctx, "SELECT bound FROM lock_bound").Scan(&bound))
	assert.Equal(t, "300ms", bound)
}
