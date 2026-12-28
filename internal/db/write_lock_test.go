package db_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

var errProbeFull = errors.New("probe ceiling reached")

// createLockProbe makes the table a ceiling test counts and fills.
func createLockProbe(t *testing.T, pool db.DB) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `CREATE TABLE lock_probe (id VARCHAR(64) NOT NULL PRIMARY KEY)`)
	require.NoError(t, err)
}

func countLockProbe(ctx context.Context, pool db.DB) (int, error) {
	row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM lock_probe`)
	if err != nil {
		return 0, err
	}
	var n int
	return n, row.Scan(&n)
}

// insertUnderCeiling is a ceiling write: count, then insert when under limit.
// The pause between the two is the window two unserialized writers both pass
// through, widened so the race reproduces on every run.
func insertUnderCeiling(pool db.DB, limit int) func(context.Context) error {
	return func(ctx context.Context) error {
		n, err := countLockProbe(ctx, pool)
		if err != nil {
			return err
		}
		if n >= limit {
			return errProbeFull
		}
		time.Sleep(25 * time.Millisecond)
		_, err = pool.Exec(ctx, `INSERT INTO lock_probe (id) VALUES ($1)`, uuid.NewString())
		return err
	}
}

// Eight writers on a pool of four race for a ceiling of three. Each holds one
// connection while it waits, so the holder never needs a fifth, and exactly
// three rows land.
func TestSerializeWrite_CeilingHoldsUnderConcurrentWriters_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		createLockProbe(t, pool)
		const limit, writers = 3, 8
		var (
			start          = make(chan struct{})
			wg             sync.WaitGroup
			admitted, full atomic.Int32
			unexpected     = make(chan error, writers)
		)
		for range writers {
			wg.Go(func() {
				<-start
				err := db.SerializeWrite(context.Background(), pool, "test.lock_probe", insertUnderCeiling(pool, limit))
				switch {
				case err == nil:
					admitted.Add(1)
				case errors.Is(err, errProbeFull):
					full.Add(1)
				default:
					unexpected <- err
				}
			})
		}
		close(start)
		wg.Wait()
		close(unexpected)
		for err := range unexpected {
			t.Errorf("unexpected error: %v", err)
		}
		assert.EqualValues(t, limit, admitted.Load())
		assert.EqualValues(t, writers-limit, full.Load())
		n, err := countLockProbe(context.Background(), pool)
		require.NoError(t, err)
		assert.Equal(t, limit, n)
	})
}

// A write that fails rolls back what it wrote and gives the lock back, on
// MySQL too, where the lock belongs to the session and the session goes back
// to the pool.
func TestSerializeWrite_FailedWriteRollsBackAndReleases_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		createLockProbe(t, pool)
		ctx := context.Background()
		boom := errors.New("write failed")
		err := db.SerializeWrite(ctx, pool, "test.lock_release", func(ctx context.Context) error {
			if _, err := pool.Exec(ctx, `INSERT INTO lock_probe (id) VALUES ($1)`, "rolled-back"); err != nil {
				return err
			}
			return boom
		})
		require.ErrorIs(t, err, boom)
		n, err := countLockProbe(ctx, pool)
		require.NoError(t, err)
		assert.Zero(t, n, "the failed write's insert must roll back")

		if pool.Engine() == "mysql" {
			name := db.WriteLockName(dbNameOf(pool), "test.lock_release")
			row, err := pool.QueryRow(ctx, `SELECT IS_USED_LOCK($1)`, name)
			require.NoError(t, err)
			var holder *int64
			require.NoError(t, row.Scan(&holder))
			assert.Nil(t, holder, "no session may still hold the lock")
		}

		// Every connection in the pool can take the lock again at once. A
		// lock left on any session would hold one of these past the deadline.
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for range 4 {
			wg.Go(func() {
				wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				errs <- db.SerializeWrite(wctx, pool, "test.lock_release", func(context.Context) error { return nil })
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			assert.NoError(t, err)
		}
	})
}

// A serialized write runs in one transaction, so it cannot open another or
// take a second lock inside the first.
func TestSerializeWrite_RefusesNestedTransactions_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		err := db.SerializeWrite(ctx, pool, "test.nested", func(ctx context.Context) error {
			if _, err := pool.Begin(ctx); !errors.Is(err, db.ErrNestedWriteLock) {
				return errors.New("Begin inside a serialized write must be refused")
			}
			return db.SerializeWrite(ctx, pool, "test.nested.inner", func(context.Context) error { return nil })
		})
		require.ErrorIs(t, err, db.ErrNestedWriteLock)
	})
}

// A write canceled while its transaction runs is rolled back on its canceled
// context, and the next write must still succeed. Each pool holds one
// connection, so every write after a canceled one gets the connection the
// canceled one used unless it was discarded. The canceled write inserts enough
// rows that the server is still rolling back when the next write begins on SQL
// Server, whose driver answers a canceled rollback without waiting for it.
func TestSerializeWrite_WriteAfterACanceledWriteSucceeds_AllDialects(t *testing.T) {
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
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			if !testdb.ShouldTest(fx.name) {
				t.Skipf("CI_DIALECT != %s", fx.name)
			}
			pool := fx.open(t)
			ctx := context.Background()
			for _, stmt := range []string{
				`CREATE TABLE rollback_digit (d INT NOT NULL)`,
				`INSERT INTO rollback_digit (d) VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)`,
				`CREATE TABLE rollback_probe (n INT NOT NULL)`,
			} {
				_, err := pool.Exec(ctx, stmt)
				require.NoError(t, err)
			}
			const fill = `INSERT INTO rollback_probe (n)
				SELECT a.d + 10 * b.d + 100 * c.d + 1000 * e.d + 10000 * f.d
				FROM rollback_digit a CROSS JOIN rollback_digit b CROSS JOIN rollback_digit c
				CROSS JOIN rollback_digit e CROSS JOIN rollback_digit f
				WHERE f.d < 2`

			const rounds = 50
			var failed []string
			for i := range rounds {
				wctx, cancel := context.WithCancel(ctx)
				err := db.SerializeWrite(wctx, pool, "test.rollback_probe", func(ctx context.Context) error {
					if _, err := pool.Exec(ctx, fill); err != nil {
						return err
					}
					cancel()
					return ctx.Err()
				})
				cancel()
				require.ErrorIs(t, err, context.Canceled)

				err = db.SerializeWrite(ctx, pool, "test.rollback_probe", func(ctx context.Context) error {
					_, err := pool.Exec(ctx, `INSERT INTO rollback_probe (n) VALUES ($1)`, -1-i)
					return err
				})
				if err != nil {
					failed = append(failed, fmt.Sprintf("round %d: %v", i, err))
				}
			}
			assert.Empty(t, failed, "%d of %d writes after a canceled write failed", len(failed), rounds)

			row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM rollback_probe`)
			require.NoError(t, err)
			var n int
			require.NoError(t, row.Scan(&n))
			assert.Equal(t, rounds-len(failed), n, "only the writes after each cancel may land")
		})
	}
}

func dbNameOf(pool db.DB) string {
	if namer, ok := pool.(interface{ DatabaseName() string }); ok {
		return namer.DatabaseName()
	}
	return ""
}

// A serialized write on the request's own connection whose context ends is
// rolled back by database/sql, which marks the transaction done before its
// rollback takes the connection. A write the request makes next on that
// connection, on a context that outlives it, must either land after the
// rollback or be refused with ErrCanceledTxOpen. It must never run inside the
// transaction and vanish with it while reporting success, and the next write
// on the pool must land.
func TestSerializeWrite_WriteOnTheRequestsConnectionAfterACancelLandsOrIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql; only SQL Server keeps a connection after a canceled transaction")
	}
	pool := testdb.MSSQLWithMaxConns(t, 1)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE rollback_digit (d INT NOT NULL)`,
		`INSERT INTO rollback_digit (d) VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)`,
		`CREATE TABLE rollback_probe (n INT NOT NULL)`,
	} {
		_, err := pool.Exec(ctx, stmt)
		require.NoError(t, err)
	}
	const fill = `INSERT INTO rollback_probe (n)
		SELECT a.d + 10 * b.d + 100 * c.d + 1000 * e.d + 10000 * f.d
		FROM rollback_digit a CROSS JOIN rollback_digit b CROSS JOIN rollback_digit c
		CROSS JOIN rollback_digit e CROSS JOIN rollback_digit f
		WHERE f.d < 2`
	count := func(n int) int {
		row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM rollback_probe WHERE n = $1`, n)
		require.NoError(t, err)
		var c int
		require.NoError(t, row.Scan(&c))
		return c
	}

	const rounds, tenant = 50, "acme"
	tenancy := db.NewMSSQLDatabaseTenancy(core.TenantIDFromCtx, db.DatabaseNameOf(pool))
	var failed []string
	refused := 0
	for i := range rounds {
		lc := db.NewLazyTenantConn(pool.SQLDB(), tenancy)
		wctx, cancel := context.WithCancel(db.WithLazyTenantConn(core.WithTenantID(ctx, tenant), lc))
		err := db.SerializeWrite(wctx, pool, "test.rollback_probe", func(ctx context.Context) error {
			if _, err := pool.Exec(ctx, fill); err != nil {
				return err
			}
			cancel()
			return ctx.Err()
		})
		cancel()
		require.ErrorIs(t, err, context.Canceled)

		after := context.WithoutCancel(wctx)
		followUp, later := -1-i, -1001-i
		followErr := func() error {
			_, err := pool.Exec(after, `INSERT INTO rollback_probe (n) VALUES ($1)`, followUp)
			return err
		}()
		// The pool has one connection, so the next write and every read
		// wait until the request gives it back.
		lc.Release(tenant)
		laterErr := db.SerializeWrite(ctx, pool, "test.rollback_probe", func(ctx context.Context) error {
			_, err := pool.Exec(ctx, `INSERT INTO rollback_probe (n) VALUES ($1)`, later)
			return err
		})

		switch {
		case followErr == nil && count(followUp) != 1:
			failed = append(failed, fmt.Sprintf("round %d: the follow-up reported success and is missing", i))
		case followErr != nil && !errors.Is(followErr, db.ErrCanceledTxOpen):
			failed = append(failed, fmt.Sprintf("round %d: the follow-up failed: %v", i, followErr))
		case followErr != nil:
			refused++
		}
		if laterErr != nil {
			failed = append(failed, fmt.Sprintf("round %d: the next write on the pool: %v", i, laterErr))
		} else if count(later) != 1 {
			failed = append(failed, fmt.Sprintf("round %d: a later write reported success and is missing", i))
		}
	}
	t.Logf("%d of %d follow-ups were refused while the rollback was pending", refused, rounds)
	assert.Empty(t, failed, "%d of %d rounds went wrong", len(failed), rounds)
}

// A lock not granted in time is an outage, whichever mapper a handler uses,
// so the caller retries rather than reading a server fault.
func TestErrWriteLockTimeout_AnswersServiceUnavailable(t *testing.T) {
	wrapped := fmt.Errorf("create flow: %w", db.ErrWriteLockTimeout)
	assert.ErrorIs(t, wrapped, core.ErrServiceUnavailable)
	assert.Equal(t, http.StatusServiceUnavailable, httpx.StatusFor(wrapped))
	assert.Equal(t, http.StatusServiceUnavailable, httpx.StoreStatusFor(wrapped))
}
