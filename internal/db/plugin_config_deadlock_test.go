//go:build !short && !mutest

package db_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// Saves wait for a row another transaction is deleting. When the delete
// commits, MySQL lets several into the gap it leaves, each then blocks the
// others' insert, and it rolls one back as the deadlock's victim. The one that
// lost runs again, or a settings save answers 503 for a write the
// database asked to have repeated.
func TestPluginConfig_ASaveThatLosesADeadlockRunsAgain(t *testing.T) {
	if !testdb.ShouldTest("mysql") {
		t.Skip("CI_DIALECT is not mysql")
	}
	saves := map[string]func(context.Context, *db.PluginConfigStore, string) error{
		"merge": func(ctx context.Context, s *db.PluginConfigStore, key string) error {
			_, err := s.Merge(ctx, "core", map[string]any{key: "saved"}, nil)
			return err
		},
		"set": func(ctx context.Context, s *db.PluginConfigStore, key string) error {
			return s.Set(ctx, "core", map[string]any{key: "saved"}, nil)
		},
	}
	for name, save := range saves {
		t.Run(name, func(t *testing.T) {
			pool := testdb.MySQLWithMaxConns(t, 12)
			store := db.NewPluginConfigStore(pool)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			// Which waiter MySQL wakes first decides whether they collide, so
			// a single round often passes without a deadlock.
			for range 60 {
				require.NoError(t, store.Set(ctx, "core", map[string]any{"dropped": "yes"}, nil))
				saveBehindADelete(ctx, t, pool, func(key string) error { return save(ctx, store, key) })
				stored, err := store.Get(ctx, "core")
				require.NoError(t, err)
				assert.NotContains(t, stored, "dropped")
				if name == "merge" {
					assert.Len(t, stored, savesBehindADelete, "every save lands")
				}
			}
		})
	}
}

const savesBehindADelete = 6

// saveBehindADelete deletes the row in a transaction, commits once every save
// waits for it, and requires that all of them succeed.
func saveBehindADelete(ctx context.Context, t *testing.T, pool db.DB, save func(key string) error) {
	t.Helper()
	conn, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `DELETE FROM sys_plugin_config WHERE tenant_id = '' AND plugin_name = 'core'`)
	require.NoError(t, err)

	done := make(chan error, savesBehindADelete)
	for i := range savesBehindADelete {
		go func() { done <- save(fmt.Sprintf("key_%d", i)) }()
	}
	require.Eventually(t, func() bool {
		waiting := 0
		r, err := pool.QueryRow(ctx, `SELECT COUNT(DISTINCT ENGINE_TRANSACTION_ID) FROM performance_schema.data_locks
			WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = 'sys_plugin_config' AND LOCK_STATUS = 'WAITING'`)
		return err == nil && r.Scan(&waiting) == nil && waiting == savesBehindADelete
	}, 10*time.Second, 5*time.Millisecond, "the saves never queued for the row")
	require.NoError(t, tx.Commit())
	for range savesBehindADelete {
		require.NoError(t, <-done)
	}
}
