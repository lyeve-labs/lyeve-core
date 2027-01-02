package db_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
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
	"github.com/lyeve-labs/lyeve-core/pkg/sqlx"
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

// A serialized write runs in one transaction, so it cannot open another.
func TestSerializeWrite_RefusesNestedTransactions_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		err := db.SerializeWrite(ctx, pool, "test.nested", func(ctx context.Context) error {
			if _, err := pool.Begin(ctx); !errors.Is(err, db.ErrNestedWriteLock) {
				return errors.New("Begin inside a serialized write must be refused")
			}
			return db.SerializeWrite(ctx, pool, "test.nested.inner", func(ctx context.Context) error {
				if _, err := pool.Begin(ctx); !errors.Is(err, db.ErrNestedWriteLock) {
					return errors.New("Begin under the second lock must be refused")
				}
				return nil
			})
		})
		require.NoError(t, err)
	})
}

// Writes that share only the lock they take second still run one after the
// other, whatever they hold when they ask for it, and the second lock lasts
// until the whole write commits. A writer that took it second waits after its
// insert, so a lock given back when the inner write returns would let the next
// one count before the row is committed.
func TestSerializeWrite_SecondLockHoldsTheCeiling_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		createLockProbe(t, pool)
		const limit, writers = 3, 9
		insert := func(ctx context.Context) error {
			return db.SerializeWrite(ctx, pool, "test.second", insertUnderCeiling(pool, limit))
		}
		thenWait := func(ctx context.Context) error {
			err := insert(ctx)
			time.Sleep(25 * time.Millisecond)
			return err
		}
		errs := make(chan error, writers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range writers {
			wg.Go(func() {
				<-start
				ctx := context.Background()
				switch i % 3 {
				case 0:
					errs <- db.SerializeWrite(ctx, pool, fmt.Sprintf("test.first.%d", i), thenWait)
				case 1:
					errs <- db.WriteInTransaction(ctx, pool, thenWait)
				default:
					errs <- insert(ctx)
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		admitted := 0
		for err := range errs {
			if err == nil {
				admitted++
				continue
			}
			require.ErrorIs(t, err, errProbeFull)
		}
		assert.Equal(t, limit, admitted)
		n, err := countLockProbe(context.Background(), pool)
		require.NoError(t, err)
		assert.Equal(t, limit, n)
	})
}

// Both locks end with the outer write, committed or failed, and a failed one
// takes the inner write's row with it. Keys the write asks for again are free
// after it too.
func TestSerializeWrite_SecondLockEndsWithTheOuterWrite_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		createLockProbe(t, pool)
		ctx := context.Background()
		boom := errors.New("outer write failed")
		keys := []string{"test.outer", "test.inner"}
		for _, outcome := range []error{nil, boom} {
			err := db.SerializeWrite(ctx, pool, keys[0], func(ctx context.Context) error {
				for _, key := range append(keys, keys...) {
					if err := db.SerializeWrite(ctx, pool, key, func(ctx context.Context) error {
						_, err := pool.Exec(ctx, `INSERT INTO lock_probe (id) VALUES ($1)`, uuid.NewString())
						return err
					}); err != nil {
						return err
					}
				}
				return outcome
			})
			require.ErrorIs(t, err, outcome)
			n, err := countLockProbe(ctx, pool)
			require.NoError(t, err)
			assert.Equal(t, 4, n, "only the committed write's four rows are there")

			for _, key := range keys {
				if pool.Engine() == "mysql" {
					row, err := pool.QueryRow(ctx, `SELECT IS_USED_LOCK($1)`, db.WriteLockName(dbNameOf(pool), key))
					require.NoError(t, err)
					var holder *int64
					require.NoError(t, row.Scan(&holder))
					assert.Nil(t, holder, "a session still holds %s", key)
				}
				wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				assert.NoError(t, db.SerializeWrite(wctx, pool, key, func(context.Context) error { return nil }))
				cancel()
			}
		}
	})
}

// A rollback to a savepoint gives back a lock taken after it on Postgres. A
// write that asks for the lock again has to hold it again, so nobody else gets
// it before the write ends.
func TestSerializeWrite_SecondLockIsHeldAgainAfterASavepoint_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		set, undo := "SAVEPOINT before_lock", "ROLLBACK TO SAVEPOINT before_lock"
		if pool.Engine() == "mssql" {
			set, undo = "SAVE TRANSACTION before_lock", "ROLLBACK TRANSACTION before_lock"
		}
		take := func(ctx context.Context) error {
			return db.SerializeWrite(ctx, pool, "test.again", func(context.Context) error { return nil })
		}
		require.NoError(t, db.SerializeWrite(context.Background(), pool, "test.savepoint", func(ctx context.Context) error {
			if _, err := pool.Exec(ctx, set); err != nil {
				return err
			}
			if err := take(ctx); err != nil {
				return err
			}
			if _, err := pool.Exec(ctx, undo); err != nil {
				return err
			}
			if err := take(ctx); err != nil {
				return err
			}
			other, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			assert.Error(t, take(other), "another write got the lock this one asked for")
			return nil
		}))
	})
}

// Two writes that take the same two locks in opposite orders wait for each
// other. The database ends it by refusing one, and MySQL can refuse both when
// the two waits meet. A refused write has ended, so asking for the lock again in
// it gets the same answer, and the retry helper around the whole write then
// lands both.
func TestSerializeWrite_LocksInOppositeOrdersAreRefusedAndRetried_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		var holding sync.WaitGroup
		holding.Add(2)
		var mu sync.Mutex
		var refused []error
		errs := make(chan error, 2)
		for _, keys := range [][2]string{{"test.a", "test.b"}, {"test.b", "test.a"}} {
			go func() {
				first := true
				errs <- sqlx.RetryOnTxConflict(context.Background(), "opposite orders", func() error {
					err := db.SerializeWrite(context.Background(), pool, keys[0], func(ctx context.Context) error {
						if first {
							first = false
							holding.Done()
							holding.Wait()
						}
						second := func() error {
							return db.SerializeWrite(ctx, pool, keys[1], func(context.Context) error { return nil })
						}
						err := second()
						if err != nil && second() != err { //nolint:errorlint // the very error is asked for
							return errors.New("a refused write asked the database for the lock again")
						}
						return err
					})
					if err != nil {
						mu.Lock()
						refused = append(refused, err)
						mu.Unlock()
					}
					return err
				})
			}()
		}
		require.NoError(t, <-errs)
		require.NoError(t, <-errs)
		require.NotEmpty(t, refused, "the two writes did not meet")
		for _, err := range refused {
			assert.Equal(t, http.StatusServiceUnavailable, httpx.StatusFor(err), "%v", err)
			assert.ErrorIs(t, err, core.ErrServiceUnavailable)
			assert.NotErrorIs(t, err, db.ErrWriteLockTimeout, "the deadlock is found before the wait runs out")
		}
	})
}

// A deadlock over rows ends the whole transaction, on MySQL with no word to the
// statements after it, which would commit alone. So whichever part of a write
// loses one and drops the error, nothing after it is stored and the write does
// not report success.
func TestSerializeWrite_LostDeadlockEndsTheWholeWrite_AllDialects(t *testing.T) {
	const loses, later = `UPDATE deadlock_probe SET n = 9 WHERE id = 20`, `UPDATE deadlock_probe SET n = 9 WHERE id = 21`
	run := func(pool db.DB, stmt string) func(context.Context) error {
		return func(ctx context.Context) error { _, err := pool.Exec(ctx, stmt); return err }
	}
	inner := func(pool db.DB, fn func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error { return db.SerializeWrite(ctx, pool, "test.inner", fn) }
	}
	retried := func(fn func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			return sqlx.RetryOnTxConflict(ctx, "retried", func() error { return fn(ctx) })
		}
	}
	// locked reads the rows with these ids for an update. MySQL reports the
	// deadlock of a read of one row by its key when it is sent, and that of any
	// other read while its rows are read.
	locked := func(pool db.DB, ids string) string {
		if pool.Engine() == "mssql" {
			return `SELECT n FROM deadlock_probe WITH (UPDLOCK) WHERE id IN (` + ids + `)`
		}
		return `SELECT n FROM deadlock_probe WHERE id IN (` + ids + `) FOR UPDATE`
	}
	readRow := func(pool db.DB, ids string) func(context.Context) error {
		return func(ctx context.Context) error {
			row, err := pool.QueryRow(ctx, locked(pool, ids))
			if err != nil {
				return err
			}
			var n int
			return row.Scan(&n)
		}
	}
	readRows := func(pool db.DB, ids string) func(context.Context) error {
		return func(ctx context.Context) error {
			rows, err := pool.Query(ctx, locked(pool, ids))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var n int
				if err := rows.Scan(&n); err != nil {
					return err
				}
			}
			return rows.Err()
		}
	}
	shapes := map[string]func(db.DB) []func(context.Context) error{
		"a locking read of one row, then a statement": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{readRow(pool, "20"), run(pool, later)}
		},
		"a locking read queried for rows, then a statement": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{readRows(pool, "20"), run(pool, later)}
		},
		"a locking read in an inner write, then a statement": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{inner(pool, readRows(pool, "20, 21")), run(pool, later)}
		},
		"a locking read in a joined write, then a statement": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{func(ctx context.Context) error {
				return db.WriteInTransaction(ctx, pool, readRows(pool, "20, 21"))
			}, run(pool, later)}
		},
		"an inner write is retried": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{retried(inner(pool, run(pool, loses)))}
		},
		"a statement in an inner write is retried": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{inner(pool, retried(run(pool, loses)))}
		},
		"a joined write is retried": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{retried(func(ctx context.Context) error {
				return db.WriteInTransaction(ctx, pool, run(pool, loses))
			})}
		},
		"an inner write follows a lost statement": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{run(pool, loses), inner(pool, run(pool, later))}
		},
		"a statement follows a lost inner write": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{inner(pool, run(pool, loses)), run(pool, later)}
		},
		"a read follows a lost statement": func(pool db.DB) []func(context.Context) error {
			return []func(context.Context) error{run(pool, loses), func(ctx context.Context) error {
				if _, err := pool.QueryRow(ctx, `SELECT 1`); err == nil && pool.Engine() == "mysql" {
					return errReadOutside
				}
				rows, err := pool.Query(ctx, `SELECT 1`)
				if err != nil {
					return err
				}
				defer rows.Close()
				if pool.Engine() == "mysql" {
					return errReadOutside
				}
				return rows.Err()
			}}
		},
	}
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		require.NoError(t, run(pool, `CREATE TABLE deadlock_probe (id INT NOT NULL PRIMARY KEY, n INT NOT NULL)`)(ctx))
		for id := range 40 {
			_, err := pool.Exec(ctx, `INSERT INTO deadlock_probe (id, n) VALUES ($1, 0)`, id)
			require.NoError(t, err)
		}
		for name, steps := range shapes {
			t.Run(name, func(t *testing.T) {
				require.NoError(t, run(pool, `UPDATE deadlock_probe SET n = 0`)(ctx))
				var dropped []error
				err, rivalErr := loseDeadlock(ctx, pool, func(ctx context.Context) {
					for _, step := range steps(pool) {
						dropped = append(dropped, step(ctx))
					}
				})
				require.NoError(t, rivalErr)
				require.Error(t, dropped[0], "the write did not lose the deadlock")
				require.Error(t, err, "the write lost its rows and reported success")
				for _, d := range dropped {
					assert.NotErrorIs(t, d, errReadOutside)
				}
				// SQL Server reports the deadlock of a read while its rows are read,
				// and its driver then refuses the commit with an error of its own.
				if pool.Engine() == "mysql" || pool.Engine() == "mssql" && !strings.HasPrefix(name, "a locking read") {
					assert.True(t, sqlx.IsRetryableTxError(err), "%v", err)
				}
				row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM deadlock_probe WHERE n IN (7, 9)`)
				require.NoError(t, err)
				var left int
				require.NoError(t, row.Scan(&left))
				assert.Zero(t, left, "part of the lost write is stored")
			})
		}
	})
}

var errReadOutside = errors.New("a read ran outside the lost transaction")

// loseDeadlock runs steps in a serialized write that holds row 1, against a
// rival that holds the rows from 10 on and waits for row 1. The first statement
// of steps that changes one of the rival's rows loses the deadlock. Which write
// loses is the database's choice, so each is told: MySQL picks the one that
// changed fewer rows. It returns what each of the two writes answered.
func loseDeadlock(ctx context.Context, pool db.DB, steps func(context.Context)) (err, rivalErr error) {
	exec := func(ctx context.Context, engine, stmt string) error {
		if engine != "" && engine != pool.Engine() {
			return nil
		}
		_, err := pool.Exec(ctx, stmt)
		return err
	}
	rivalHolds, bothHold := make(chan struct{}), make(chan struct{})
	rival := make(chan error, 1)
	go func() {
		rival <- db.WriteInTransaction(ctx, pool, func(ctx context.Context) error {
			err := errors.Join(
				exec(ctx, "postgres", `SET LOCAL deadlock_timeout = '60s'`),
				exec(ctx, "", `UPDATE deadlock_probe SET n = 5 WHERE id >= 10`))
			close(rivalHolds)
			<-bothHold
			if err != nil {
				return err
			}
			return exec(ctx, "", `UPDATE deadlock_probe SET n = 5 WHERE id = 1`)
		})
	}()
	<-rivalHolds
	err = db.SerializeWrite(ctx, pool, "test.outer", func(ctx context.Context) error {
		err := errors.Join(
			exec(ctx, "mssql", `SET DEADLOCK_PRIORITY LOW`),
			exec(ctx, "", `UPDATE deadlock_probe SET n = 7 WHERE id = 1`))
		close(bothHold)
		if err == nil {
			steps(ctx)
		}
		return err
	})
	return err, <-rival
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
