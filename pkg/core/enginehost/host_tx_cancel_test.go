//go:build !mutest

package enginehost

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// canceledTxRounds is how many transactions each case cancels. Whether the
// server is still rolling back when the next request arrives is a race, so one
// round proves little.
const canceledTxRounds = 50

// A plugin's long transaction begins through the host's querier and runs on
// the request's context or a deadline of its own, either of which can end it.
// On SQL Server the driver answered the rollback that follows before the
// server finished it and kept the connection, and the next write on it failed
// or ran inside the transaction and was undone with it. This cancels a
// host-begun transaction between statements, then writes through the host on
// the request's connection and on a pool of one connection. The follow-up must
// land or be refused with db.ErrCanceledTxOpen, never report success and
// vanish, and the pool write must land.
func TestHostQuerier_WriteAfterACanceledTransactionLandsOnSQLServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql; only SQL Server keeps a connection after a canceled transaction")
	}
	base := testdb.MSSQLWithMaxConns(t, 1)
	pool := db.NewSlowQueryTracer(base, 50)
	h := NewHost(pool, base.SQLDB(), nil, nil, "test")
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE cancel_digit (d INT NOT NULL)`,
		`INSERT INTO cancel_digit (d) VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)`,
		`CREATE TABLE cancel_probe (n INT NOT NULL)`,
	} {
		_, err := h.Querier(ctx).Exec(ctx, stmt)
		require.NoError(t, err)
	}
	// 20,000 rows, so the rollback has work to do on the server.
	const fill = `INSERT INTO cancel_probe (n)
		SELECT a.d + 10 * b.d + 100 * c.d + 1000 * e.d + 10000 * f.d
		FROM cancel_digit a CROSS JOIN cancel_digit b CROSS JOIN cancel_digit c
		CROSS JOIN cancel_digit e CROSS JOIN cancel_digit f
		WHERE f.d < 2`
	landed := func(n int) bool {
		row, err := h.Querier(ctx).QueryRow(ctx, `SELECT COUNT(*) FROM cancel_probe WHERE n = $1`, n)
		require.NoError(t, err)
		var count int
		require.NoError(t, row.Scan(&count))
		return count == 1
	}
	// An unrelated request's write, in a transaction of its own on the pool.
	write := func(n int) error {
		tx, err := h.Querier(ctx).Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cancel_probe (n) VALUES ($1)`, n); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("insert: %w", err)
		}
		return tx.Commit(ctx)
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
				tx, err := h.Querier(wctx).Begin(wctx)
				require.NoError(t, err)
				_, err = tx.Exec(wctx, fill)
				require.NoError(t, err)
				cancel()
				_ = tx.Rollback(wctx)

				if lc != nil {
					// A write the request makes after its context ended,
					// on context.WithoutCancel, still runs on its own
					// connection.
					after := context.WithoutCancel(wctx)
					followUp := -offset - 1 - i
					_, err := h.Querier(after).Exec(after, `INSERT INTO cancel_probe (n) VALUES ($1)`, followUp)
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
				if err := write(next); err != nil {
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
