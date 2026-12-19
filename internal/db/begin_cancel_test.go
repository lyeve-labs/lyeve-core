package db_test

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
)

// canceledTxRounds is how many transactions each case cancels. Whether the
// server is still rolling back when the next request arrives is a race, so one
// round proves little.
const canceledTxRounds = 50

// sleepStatement waits on the server long enough for the test to cancel it.
func sleepStatement(engine string) string {
	switch engine {
	case "mssql":
		return "WAITFOR DELAY '00:00:05'"
	case "mysql":
		return "SELECT SLEEP(5)"
	default:
		return "SELECT pg_sleep(5)"
	}
}

// cancelMoments are the two points a transaction's context ends at: while a
// statement waits on the server, and between statements, so that only the
// rollback that follows meets the ended context.
var cancelMoments = []struct {
	name         string
	midStatement bool
}{
	{"mid-statement", true},
	{"between statements", false},
}

// writeInTransaction writes one row in a transaction of its own on the pool,
// the way an unrelated request does.
func writeInTransaction(pool db.DB, n int) error {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	q, args := db.RewritePlaceholders(`INSERT INTO cancel_probe (n) VALUES ($1)`, pool.Engine(), []any{n})
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// createCancelProbe makes a table and the statement that fills it with 20,000
// rows, so a rollback has work to do on the server.
func createCancelProbe(t *testing.T, exec func(context.Context, string) error) string {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE cancel_digit (d INT NOT NULL)`,
		`INSERT INTO cancel_digit (d) VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)`,
		`CREATE TABLE cancel_probe (n INT NOT NULL)`,
	} {
		require.NoError(t, exec(ctx, stmt))
	}
	return `INSERT INTO cancel_probe (n)
		SELECT a.d + 10 * b.d + 100 * c.d + 1000 * e.d + 10000 * f.d
		FROM cancel_digit a CROSS JOIN cancel_digit b CROSS JOIN cancel_digit c
		CROSS JOIN cancel_digit e CROSS JOIN cancel_digit f
		WHERE f.d < 2`
}

// A transaction whose context ends is rolled back, and on SQL Server the
// driver answered that rollback before the server finished it and kept the
// connection. The next request written on it made the server end the session,
// and that request failed with "Read: EOF". Each case begins a transaction the
// way the engine hands one out, fills a table, cancels, rolls back, and then
// writes: on the request's own connection with a context that outlives the
// request, as a follow-up write does, and in a new transaction on a pool of
// one connection. Every write must succeed.
func TestBegin_WriteAfterACanceledTransactionSucceeds_AllDialects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping multi-dialect integration test in short mode")
	}
	fixtures := []struct {
		name string
		open func(t *testing.T) db.DB
	}{
		{"postgres", func(t *testing.T) db.DB { return testdb.PostgresWithMaxConns(t, 1) }},
		{"mysql", func(t *testing.T) db.DB { return testdb.MySQLWithMaxConns(t, 1) }},
		{"mssql", func(t *testing.T) db.DB { return testdb.MSSQLWithMaxConns(t, 1) }},
	}
	starts := []struct {
		name   string
		pinned bool
		begin  func(ctx context.Context, pool db.DB) (*sql.Tx, error)
	}{
		{"begin", false, func(ctx context.Context, pool db.DB) (*sql.Tx, error) { return pool.Begin(ctx) }},
		{"begin isolated", false, func(ctx context.Context, pool db.DB) (*sql.Tx, error) {
			iso, ok := pool.(interface {
				BeginIsolated(context.Context, sql.IsolationLevel) (*sql.Tx, error)
			})
			if !ok {
				return nil, fmt.Errorf("pool %T cannot begin at a level", pool)
			}
			return iso.BeginIsolated(ctx, sql.LevelReadCommitted)
		}},
		{"begin on the request's connection", true, func(ctx context.Context, pool db.DB) (*sql.Tx, error) {
			return pool.Begin(ctx)
		}},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			if !testdb.ShouldTest(fx.name) {
				t.Skipf("CI_DIALECT != %s", fx.name)
			}
			pool := fx.open(t)
			fill := createCancelProbe(t, func(ctx context.Context, q string) error {
				_, err := pool.Exec(ctx, q)
				return err
			})
			sleep := sleepStatement(pool.Engine())
			for _, st := range starts {
				for _, mc := range cancelMoments {
					t.Run(st.name+"/"+mc.name, func(t *testing.T) {
						var failed []string
						for i := range canceledTxRounds {
							ctx, cancel := context.WithCancel(context.Background())
							var conn *sql.Conn
							if st.pinned {
								var err error
								conn, err = pool.Conn(context.Background())
								require.NoError(t, err)
								ctx = db.WithTenantConn(ctx, conn)
							}
							tx, err := st.begin(ctx, pool)
							require.NoError(t, err)
							_, err = tx.ExecContext(ctx, fill)
							require.NoError(t, err)
							if mc.midStatement {
								stop := time.AfterFunc(20*time.Millisecond, cancel)
								_, err = tx.ExecContext(ctx, sleep)
								stop.Stop()
								require.Error(t, err, "the wait outlived its canceled context")
							}
							cancel()
							_ = tx.Rollback()

							if conn != nil && fx.name == "mssql" {
								// A write the request makes after its context
								// ended, on context.WithoutCancel, still runs on
								// its own connection. Postgres and MySQL may drop
								// the connection when its context ends, and the
								// write then fails as a closed connection, so
								// this holds SQL Server, which keeps it.
								after := db.WithTenantConn(context.Background(), conn)
								if _, err := pool.Exec(after, `INSERT INTO cancel_probe (n) VALUES ($1)`, -1-i); err != nil {
									failed = append(failed, fmt.Sprintf("round %d, the request's connection: %v", i, err))
								}
							}
							if conn != nil {
								_ = conn.Close()
							}
							if err := writeInTransaction(pool, -1-i); err != nil {
								failed = append(failed, fmt.Sprintf("round %d, the pool: %v", i, err))
							}
						}
						assert.Empty(t, failed, "%d writes after %d canceled transactions failed", len(failed), canceledTxRounds)
					})
				}
			}
		})
	}
}
