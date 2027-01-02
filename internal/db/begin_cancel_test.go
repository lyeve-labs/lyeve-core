package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// canceledTxRounds is how many transactions each case cancels. Whether the
// server is still rolling back when the next request arrives is a race, so one
// round proves little.
const canceledTxRounds = 50

// A transaction whose context ends is rolled back, and on SQL Server the
// driver answered that rollback before the server finished it and kept the
// connection. The next request written on it failed, or ran inside the
// transaction and was undone with it. Each case begins a transaction, fills a
// table so the rollback has work to do, cancels between statements, rolls
// back, and then writes: on the request's own connection with a context that
// outlives the request, as a follow-up write does, and in a new transaction on
// a pool of one connection. The follow-up must land or be refused with
// ErrCanceledTxOpen, never report success and vanish, and the pool write must
// land.
func TestBegin_WriteAfterACanceledTransactionLandsOnSQLServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql; only SQL Server keeps a connection after a canceled transaction")
	}
	pool := testdb.MSSQLWithMaxConns(t, 1)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE cancel_digit (d INT NOT NULL)`,
		`INSERT INTO cancel_digit (d) VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)`,
		`CREATE TABLE cancel_probe (n INT NOT NULL)`,
	} {
		_, err := pool.Exec(ctx, stmt)
		require.NoError(t, err)
	}
	// 20,000 rows, so the rollback has work to do on the server.
	const fill = `INSERT INTO cancel_probe (n)
		SELECT a.d + 10 * b.d + 100 * c.d + 1000 * e.d + 10000 * f.d
		FROM cancel_digit a CROSS JOIN cancel_digit b CROSS JOIN cancel_digit c
		CROSS JOIN cancel_digit e CROSS JOIN cancel_digit f
		WHERE f.d < 2`
	insert := func(ctx context.Context, n int) error {
		_, err := pool.Exec(ctx, `INSERT INTO cancel_probe (n) VALUES ($1)`, n)
		return err
	}
	landed := func(n int) bool {
		row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM cancel_probe WHERE n = $1`, n)
		require.NoError(t, err)
		var count int
		require.NoError(t, row.Scan(&count))
		return count == 1
	}
	// An unrelated request's write, in a transaction of its own on the pool.
	writeInTransaction := func(n int) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		q, args := db.RewritePlaceholders(`INSERT INTO cancel_probe (n) VALUES ($1)`, pool.Engine(), []any{n})
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("insert: %w", err)
		}
		return tx.Commit()
	}

	const tenant = "acme"
	tenancy := db.NewMSSQLDatabaseTenancy(core.TenantIDFromCtx, db.DatabaseNameOf(pool))
	for c, pinned := range []bool{false, true} {
		name := "pool"
		if pinned {
			name = "request's connection"
		}
		// Each case writes its own values, so a row one case left cannot
		// stand in for another's.
		offset := 10000 * c
		t.Run(name, func(t *testing.T) {
			var failed []string
			refused := 0
			for i := range canceledTxRounds {
				wctx, cancel := context.WithCancel(ctx)
				var lc *db.LazyTenantConn
				if pinned {
					lc = db.NewLazyTenantConn(pool.SQLDB(), tenancy)
					wctx = db.WithLazyTenantConn(core.WithTenantID(wctx, tenant), lc)
				}
				tx, err := pool.Begin(wctx)
				require.NoError(t, err)
				_, err = tx.ExecContext(wctx, fill)
				require.NoError(t, err)
				cancel()
				_ = tx.Rollback()

				if lc != nil {
					// A write the request makes after its context ended,
					// on context.WithoutCancel, still runs on its own
					// connection.
					followUp := -offset - 1 - i
					err := insert(context.WithoutCancel(wctx), followUp)
					// The pool has one connection, so the row is read after
					// the request gives it back.
					lc.Release(tenant)
					// It may be refused while the rollback is pending,
					// and must never report success and vanish.
					switch {
					case err == nil && !landed(followUp):
						failed = append(failed, fmt.Sprintf("round %d, the request's connection: reported success, row missing", i))
					case err != nil && !errors.Is(err, db.ErrCanceledTxOpen):
						failed = append(failed, fmt.Sprintf("round %d, the request's connection: %v", i, err))
					case err != nil:
						refused++
					}
				}
				next := -offset - 1001 - i
				if err := writeInTransaction(next); err != nil {
					failed = append(failed, fmt.Sprintf("round %d, the pool: %v", i, err))
				} else if !landed(next) {
					failed = append(failed, fmt.Sprintf("round %d, the pool: reported success, row missing", i))
				}
			}
			t.Logf("%d of %d follow-ups were refused while the rollback was pending", refused, canceledTxRounds)
			assert.Empty(t, failed, "%d writes after %d canceled transactions failed", len(failed), canceledTxRounds)
		})
	}
}

// The refusal is armed when a transaction begins. This drives one SQL Server
// connection from the engine's connector without database/sql, so nothing
// rolls back on its own: once the caller's context ends, a prepare is refused
// while the transaction is open and allowed again after its rollback.
func TestMSSQLCancelConn_BeginArmsTheRefusalUntilTheRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	_, dsn := testdb.MSSQLWithDSN(t)
	connector, err := db.MSSQLCancelConnector(dsn)
	require.NoError(t, err)
	ctx := context.Background()
	conn, err := connector.Connect(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	beginner, ok := conn.(driver.ConnBeginTx)
	require.True(t, ok, "%T cannot begin with a context", conn)
	preparer, ok := conn.(driver.ConnPrepareContext)
	require.True(t, ok, "%T cannot prepare with a context", conn)

	caller, cancel := context.WithCancel(ctx)
	tx, err := beginner.BeginTx(caller, driver.TxOptions{})
	require.NoError(t, err)
	cancel()

	_, err = preparer.PrepareContext(ctx, "SELECT 1")
	require.ErrorIs(t, err, db.ErrCanceledTxOpen, "a prepare while the canceled transaction is open")

	require.NoError(t, tx.Rollback())
	stmt, err := preparer.PrepareContext(ctx, "SELECT 1")
	require.NoError(t, err, "a prepare after the rollback")
	require.NoError(t, stmt.Close())
}

// A refused statement is an outage the caller may retry, never a closed
// connection, which database/sql would act on, nor a canceled request.
func TestErrCanceledTxOpen_AnswersServiceUnavailable(t *testing.T) {
	wrapped := fmt.Errorf("unrotate session: %w", db.ErrCanceledTxOpen)
	assert.ErrorIs(t, wrapped, core.ErrServiceUnavailable)
	assert.NotErrorIs(t, wrapped, driver.ErrBadConn)
	assert.NotErrorIs(t, wrapped, context.Canceled)
	assert.NotErrorIs(t, wrapped, context.DeadlineExceeded)
	assert.Equal(t, http.StatusServiceUnavailable, httpx.StatusFor(wrapped))
	assert.Equal(t, http.StatusServiceUnavailable, httpx.StoreStatusFor(wrapped))
}
