//go:build !mutest

package db_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
)

// The install-wide account list pages by created_at and id, and an index in
// that order spares each page a sort of every account.
func TestMigrations_IndexTheAccountListOrder(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		query := map[string]string{
			"postgres": `SELECT COUNT(*) FROM pg_indexes WHERE tablename = 'sys_users' AND indexname = 'idx_sys_users_created'`,
			"mysql":    `SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'sys_users' AND index_name = 'idx_sys_users_created'`,
			"mssql":    `SELECT COUNT(*) FROM sys.indexes WHERE name = 'idx_sys_users_created' AND object_id = OBJECT_ID(N'sys_users')`,
		}[pool.Engine()]
		row, err := pool.QueryRow(context.Background(), query)
		require.NoError(t, err)
		var n int
		require.NoError(t, row.Scan(&n))
		require.Equal(t, 1, n)
	})
}
