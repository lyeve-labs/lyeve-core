//go:build !mutest

package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// TestContentStore_TenantColumnPresent_TakesNoTableLock proves that a cold
// store's first read of a table whose tenant column already exists does not
// queue behind an open transaction on that table. Postgres takes ACCESS
// EXCLUSIVE for ALTER TABLE before it checks IF NOT EXISTS, so a heal that
// always ran the ALTER waited for every open reader, and every later reader
// waited for it.
func TestContentStore_TenantColumnPresent_TakesNoTableLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.Postgres(t)
	ctx := context.Background()

	const schemaName = "tenant_column_lock"
	setupContentStore(t, pool, schemaName)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(ctx, "SELECT 1 FROM "+domain.TableName(schemaName)+" LIMIT 1"); err != nil {
		t.Fatalf("open reader: %v", err)
	}

	cold := db.NewContentStore(pool, newTestRegistry(t, pool).Source())
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := cold.List(readCtx, schemaName, 25, 0, nil); err != nil {
		t.Fatalf("first read behind an open transaction: %v", err)
	}
}

// TestContentStore_TenantColumnMissing_IsAdded proves the catalog check still
// lets the heal run on a table created without its tenant column.
func TestContentStore_TenantColumnMissing_IsAdded(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.Postgres(t)
	ctx := context.Background()

	const schemaName = "tenant_column_heal"
	setupContentStore(t, pool, schemaName)
	table := domain.TableName(schemaName)
	if _, err := pool.Exec(ctx, "ALTER TABLE "+table+" DROP COLUMN tenant_id CASCADE"); err != nil {
		t.Fatalf("drop tenant column: %v", err)
	}

	cold := db.NewContentStore(pool, newTestRegistry(t, pool).Source())
	if _, err := cold.List(ctx, schemaName, 25, 0, nil); err != nil {
		t.Fatalf("read after the column was dropped: %v", err)
	}
	var n int
	row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_name = $1 AND column_name = 'tenant_id'`, table)
	if err != nil {
		t.Fatalf("read catalog: %v", err)
	}
	if err := row.Scan(&n); err != nil {
		t.Fatalf("scan catalog: %v", err)
	}
	if n != 1 {
		t.Fatalf("tenant_id columns on %s = %d, want 1", table, n)
	}
}
