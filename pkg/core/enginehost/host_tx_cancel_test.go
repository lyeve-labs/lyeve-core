//go:build !mutest

package enginehost

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A plugin's long transaction begins through the host's querier and runs on
// the request's context or a deadline of its own, either of which can end it
// mid-statement. On SQL Server the driver answered the rollback that follows
// before the server finished it and kept the connection, and the next caller
// to write on it failed, the request itself on its own connection or whoever
// took it from the pool next. This cancels a host-begun transaction while a
// statement waits on the server, or between statements so that only the
// rollback meets the ended context, then writes through the host on the
// request's connection and on a pool of one connection. Every write must
// succeed.
func TestHostQuerier_WriteAfterACanceledTransactionSucceeds_AllDialects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping multi-dialect integration test in short mode")
	}
	fixtures := []struct {
		name  string
		open  func(t *testing.T) db.DB
		sleep string
	}{
		{"postgres", func(t *testing.T) db.DB { return testdb.PostgresWithMaxConns(t, 1) }, "SELECT pg_sleep(5)"},
		{"mysql", func(t *testing.T) db.DB { return testdb.MySQLWithMaxConns(t, 1) }, "SELECT SLEEP(5)"},
		{"mssql", func(t *testing.T) db.DB { return testdb.MSSQLWithMaxConns(t, 1) }, "WAITFOR DELAY '00:00:05'"},
	}
	starts := []struct {
		name   string
		pinned bool
		begin  func(ctx context.Context, q core.Querier) (core.Tx, error)
	}{
		{"begin", false, func(ctx context.Context, q core.Querier) (core.Tx, error) { return q.Begin(ctx) }},
		{"begin isolated", false, func(ctx context.Context, q core.Querier) (core.Tx, error) {
			iso, ok := q.(core.IsolatedTxBeginner)
			if !ok {
				return nil, fmt.Errorf("querier %T cannot begin at a level", q)
			}
			return iso.BeginIsolated(ctx, core.IsolationReadCommitted)
		}},
		{"begin on the request's connection", true, func(ctx context.Context, q core.Querier) (core.Tx, error) { return q.Begin(ctx) }},
	}
	const rounds = 50
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			if !testdb.ShouldTest(fx.name) {
				t.Skipf("CI_DIALECT != %s", fx.name)
			}
			base := fx.open(t)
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

			// An unrelated request's write, in a transaction of its own on the
			// pool.
			write := func(n int) error {
				tx, err := h.Querier(ctx).Begin(ctx)
				if err != nil {
					return fmt.Errorf("begin: %w", err)
				}
				if _, err := tx.Exec(ctx, `INSERT INTO cancel_probe (n) VALUES ($1)`, n); err != nil {
					_ = tx.Rollback(ctx)
					return fmt.Errorf("insert: %w", err)
				}
				if err := tx.Commit(ctx); err != nil {
					return fmt.Errorf("commit: %w", err)
				}
				return nil
			}

			for _, st := range starts {
				for _, midStatement := range []bool{true, false} {
					name := st.name + "/between statements"
					if midStatement {
						name = st.name + "/mid-statement"
					}
					t.Run(name, func(t *testing.T) {
						var failed []string
						for i := range rounds {
							wctx, cancel := context.WithCancel(ctx)
							var conn *sql.Conn
							if st.pinned {
								var err error
								conn, err = base.Conn(ctx)
								require.NoError(t, err)
								wctx = db.WithTenantConn(wctx, conn)
							}
							tx, err := st.begin(wctx, h.Querier(wctx))
							require.NoError(t, err)
							_, err = tx.Exec(wctx, fill)
							require.NoError(t, err)
							if midStatement {
								stop := time.AfterFunc(20*time.Millisecond, cancel)
								_, err = tx.Exec(wctx, fx.sleep)
								stop.Stop()
								require.Error(t, err, "the wait outlived its canceled context")
							}
							cancel()
							_ = tx.Rollback(wctx)

							if conn != nil && fx.name == "mssql" {
								// A write the request makes after its context
								// ended, on context.WithoutCancel, still runs on
								// its own connection. Postgres and MySQL may drop
								// the connection when its context ends, and the
								// write then fails as a closed connection, so
								// this holds SQL Server, which keeps it.
								after := db.WithTenantConn(ctx, conn)
								if _, err := h.Querier(after).Exec(after, `INSERT INTO cancel_probe (n) VALUES ($1)`, -1-i); err != nil {
									failed = append(failed, fmt.Sprintf("round %d, the request's connection: %v", i, err))
								}
							}
							if conn != nil {
								_ = conn.Close()
							}
							if err := write(-1 - i); err != nil {
								failed = append(failed, fmt.Sprintf("round %d, the pool: %v", i, err))
							}
						}
						assert.Empty(t, failed, "%d writes after %d canceled transactions failed", len(failed), rounds)
					})
				}
			}
		})
	}
}
