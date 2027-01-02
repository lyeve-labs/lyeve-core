package db_test

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// poolsOfSize runs fn on a pool of size connections for each enabled dialect,
// with the statement that sleeps for the given number of seconds there.
func poolsOfSize(t *testing.T, size int, fn func(t *testing.T, pool db.DB, sleep string)) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	dialects := []struct {
		name  string
		open  func(*testing.T, int) db.DB
		sleep string
	}{
		{"postgres", testdb.PostgresWithMaxConns, "SELECT pg_sleep(0.6)"},
		{"mysql", testdb.MySQLWithMaxConns, "SELECT SLEEP(0.6)"},
		{"mssql", testdb.MSSQLWithMaxConns, "WAITFOR DELAY '00:00:00.600'"},
	}
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("%s not enabled", d.name)
			}
			fn(t, d.open(t, size), d.sleep)
		})
	}
}

// holdAll takes every connection of the pool around the bounded acquire, the
// way requests stuck on a stalled database hold them.
func holdAll(t *testing.T, pool db.DB, n int) func() {
	t.Helper()
	held := make([]*sql.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := pool.SQLDB().Conn(context.Background())
		require.NoError(t, err)
		held = append(held, c)
	}
	// A test may release from a timer goroutine while the cleanup releases
	// from the test's own, so the connections are closed once, by whichever
	// comes first, and the other waits for it.
	var once sync.Once
	release := func() {
		once.Do(func() {
			for _, c := range held {
				_ = c.Close()
			}
		})
	}
	t.Cleanup(release)
	return release
}

const testBound = 200 * time.Millisecond

// Every way a query borrows a connection from a full pool gives up at the
// bound with the busy refusal, and a second borrow in the same request is
// refused at once rather than queuing for another bound.
func TestAcquire_FullPoolRefusesWithinTheBound(t *testing.T) {
	poolsOfSize(t, 2, func(t *testing.T, pool db.DB, _ string) {
		release := holdAll(t, pool, 2)
		borrows := map[string]func(context.Context) error{
			"QueryRow": func(ctx context.Context) error { _, err := pool.QueryRow(ctx, "SELECT 1"); return err },
			"Query": func(ctx context.Context) error {
				rows, err := pool.Query(ctx, "SELECT 1")
				if err == nil {
					_ = rows.Close()
				}
				return err
			},
			"Exec": func(ctx context.Context) error { _, err := pool.Exec(ctx, "SELECT 1"); return err },
			"Begin": func(ctx context.Context) error {
				tx, err := pool.Begin(ctx)
				if err == nil {
					_ = tx.Rollback()
				}
				return err
			},
			"Conn": func(ctx context.Context) error {
				c, err := pool.Conn(ctx)
				if err == nil {
					_ = c.Close()
				}
				return err
			},
			"Ping": func(ctx context.Context) error { return pool.Ping(ctx) },
		}
		for name, borrow := range borrows {
			ctx, scope := engine.WithAcquireScope(context.Background(), testBound)
			start := time.Now()
			err := borrow(ctx)
			elapsed := time.Since(start)
			require.ErrorIs(t, err, core.ErrDatabaseBusy, name)
			assert.True(t, scope.Refused(), name)
			assert.GreaterOrEqual(t, elapsed, testBound, name)
			assert.Less(t, elapsed, testBound+time.Second, name)

			start = time.Now()
			require.ErrorIs(t, borrow(ctx), core.ErrDatabaseBusy, name)
			assert.Less(t, time.Since(start), testBound/2, "%s: a refused request is refused again at once", name)
		}

		release()
		ctx, _ := engine.WithAcquireScope(context.Background(), testBound)
		_, err := pool.Exec(ctx, "SELECT 1")
		require.NoError(t, err)
	})
}

// The bound covers the wait for a connection alone. A query that got one runs
// as long as its own context allows.
func TestAcquire_BoundDoesNotLimitTheQuery(t *testing.T) {
	poolsOfSize(t, 1, func(t *testing.T, pool db.DB, sleep string) {
		ctx, scope := engine.WithAcquireScope(context.Background(), testBound)
		_, err := pool.Exec(ctx, sleep)
		require.NoError(t, err)
		rows, err := pool.Query(ctx, sleep)
		require.NoError(t, err)
		for rows.Next() {
			var v any
			require.NoError(t, rows.Scan(&v))
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.False(t, scope.Refused())
	})
}

// Rows and a transaction keep their connection until they end, and then hand
// it back to the pool.
func TestAcquire_HeldResultsReturnTheirConnection(t *testing.T) {
	poolsOfSize(t, 1, func(t *testing.T, pool db.DB, _ string) {
		fresh := func() context.Context {
			ctx, _ := engine.WithAcquireScope(context.Background(), testBound)
			return ctx
		}
		rows, err := pool.Query(fresh(), "SELECT 1")
		require.NoError(t, err)
		_, err = pool.Exec(fresh(), "SELECT 1")
		require.ErrorIs(t, err, core.ErrDatabaseBusy, "open rows hold the only connection")
		require.NoError(t, rows.Close())
		require.Eventually(t, func() bool { _, err := pool.Exec(fresh(), "SELECT 1"); return err == nil }, 5*time.Second, 20*time.Millisecond)

		row, err := pool.QueryRow(fresh(), "SELECT 1")
		require.NoError(t, err)
		var one int
		require.NoError(t, row.Scan(&one))
		require.Eventually(t, func() bool { _, err := pool.Exec(fresh(), "SELECT 1"); return err == nil }, 5*time.Second, 20*time.Millisecond)

		tx, err := pool.Begin(fresh())
		require.NoError(t, err)
		_, err = pool.Exec(fresh(), "SELECT 1")
		require.ErrorIs(t, err, core.ErrDatabaseBusy, "an open transaction holds the only connection")
		require.NoError(t, tx.Commit())
		require.Eventually(t, func() bool { _, err := pool.Exec(fresh(), "SELECT 1"); return err == nil }, 5*time.Second, 20*time.Millisecond)
	})
}

// Work that is not a request, such as a scheduled job or a tenant purge,
// carries no scope and waits for its connection as long as its own context
// allows, past the bound a request gets.
func TestAcquire_NoScopeWaitsPastTheBound(t *testing.T) {
	poolsOfSize(t, 1, func(t *testing.T, pool db.DB, _ string) {
		release := holdAll(t, pool, 1)
		hold := db.AcquireWaitLimit + 500*time.Millisecond
		time.AfterFunc(hold, release)

		start := time.Now()
		_, err := pool.Exec(context.Background(), "SELECT 1")
		require.NoError(t, err)
		assert.GreaterOrEqual(t, time.Since(start), hold)
	})
}

// countingTenancy isolates nothing and counts what the session did, so a
// test sees a hook open its own tenant session and close it.
type countingTenancy struct{ applied, reset atomic.Int64 }

func (c *countingTenancy) Apply(context.Context, *sql.Conn) error { c.applied.Add(1); return nil }
func (*countingTenancy) Tenant(context.Context) string            { return "" }

func (c *countingTenancy) Reset(context.Context, *sql.Conn) error { c.reset.Add(1); return nil }

// A hook queued by a request that the shedder already refused runs on its
// own terms: it outlives the request, waits past the request's short bound
// for a connection, and writes its row. The request's tenant session keeps
// the refusal for the rest of the request, so the hook opens a session of
// its own, and closes it when it returns.
func TestAcquire_HookFromAShedRequestWritesItsRow(t *testing.T) {
	poolsOfSize(t, 1, func(t *testing.T, pool db.DB, _ string) {
		_, err := pool.Exec(context.Background(), "CREATE TABLE hook_rows (n INT)")
		require.NoError(t, err)

		workers := engine.NewWorkerPool(engine.WorkerPoolConfig{Size: 1})
		t.Cleanup(workers.Shutdown)
		hooks := engine.NewAsyncHookExecutor(workers, engine.AsyncHookConfig{Timeout: 10 * time.Second})
		require.True(t, hooks.Enabled())

		release := holdAll(t, pool, 1)
		tenancy := &countingTenancy{}
		ctx := db.WithLazyTenantConn(core.WithTenantID(context.Background(), "acme"), db.NewLazyTenantConn(pool.SQLDB(), tenancy))
		ctx, scope := engine.WithAcquireScope(ctx, db.AcquireWaitLimit)
		scope.Shed(50 * time.Millisecond)
		_, err = pool.Exec(ctx, "SELECT 1")
		require.ErrorIs(t, err, core.ErrDatabaseBusy)

		wrote := make(chan error, 1)
		hooks.Run(ctx, "after_create", engine.HookContext{}, func(hookCtx context.Context) error {
			_, err := pool.Exec(hookCtx, "INSERT INTO hook_rows (n) VALUES ($1)", 1)
			wrote <- err
			return err
		})
		time.AfterFunc(300*time.Millisecond, release)

		select {
		case err := <-wrote:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("the hook never wrote")
		}
		var n int
		row, err := pool.QueryRow(context.Background(), "SELECT COUNT(*) FROM hook_rows")
		require.NoError(t, err)
		require.NoError(t, row.Scan(&n))
		assert.Equal(t, 1, n)
		assert.True(t, scope.Refused(), "the request's own refusal stands")
		assert.Equal(t, int64(1), tenancy.applied.Load(), "the hook opened its own tenant session")
		assert.Eventually(t, func() bool { return tenancy.reset.Load() == 1 }, 5*time.Second, 10*time.Millisecond,
			"the hook's session is closed when it returns")
	})
}

// The acquires of a request feed the shedder's signal only when they found
// every connection in use.
func TestAcquire_WaitSignalCountsOnlyQueuedAcquires(t *testing.T) {
	poolsOfSize(t, 2, func(t *testing.T, pool db.DB, _ string) {
		ctx, _ := engine.WithAcquireScope(context.Background(), testBound)
		db.TakeAcquireWaits()
		_, err := pool.Exec(ctx, "SELECT 1")
		require.NoError(t, err)
		assert.Zero(t, db.TakeAcquireWaits().Ended, "a pool with room queues nothing")

		holdAll(t, pool, 2)
		ctx, _ = engine.WithAcquireScope(context.Background(), testBound)
		_, err = pool.Exec(ctx, "SELECT 1")
		require.ErrorIs(t, err, core.ErrDatabaseBusy)
		w := db.TakeAcquireWaits()
		assert.Equal(t, int64(1), w.Ended)
		assert.GreaterOrEqual(t, w.Shortest, testBound)
	})
}

// On SQL Server a transaction whose context ends is rolled back on the
// server after the driver has stopped waiting for it. A transaction begun
// on a borrowed connection hands that connection back to the pool once it
// ends, and the next borrower of the pool's only connection has to find it
// usable and its write landed.
func TestAcquire_CanceledTransactionLeavesTheConnectionUsableOnSQLServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("mssql not enabled")
	}
	pool := testdb.MSSQLWithMaxConns(t, 1)
	_, err := pool.Exec(context.Background(), "CREATE TABLE tx_rows (n INT)")
	require.NoError(t, err)
	request := func() context.Context {
		ctx, _ := engine.WithAcquireScope(context.Background(), db.AcquireWaitLimit)
		return ctx
	}
	const rounds = 20
	for i := 0; i < rounds; i++ {
		ctx, cancel := context.WithCancel(request())
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		for j := 0; j < 50; j++ {
			_, err = tx.ExecContext(ctx, "INSERT INTO tx_rows (n) VALUES (@p1)", -1)
			require.NoError(t, err)
		}
		cancel()
		_ = tx.Rollback() // err suppressed: the canceled context may have rolled it back already

		_, err = pool.Exec(request(), "INSERT INTO tx_rows (n) VALUES ($1)", i)
		require.NoError(t, err, "round %d", i)
	}
	var kept, undone int
	row, err := pool.QueryRow(request(), "SELECT COUNT(CASE WHEN n >= 0 THEN 1 END), COUNT(CASE WHEN n < 0 THEN 1 END) FROM tx_rows")
	require.NoError(t, err)
	require.NoError(t, row.Scan(&kept, &undone))
	assert.Equal(t, rounds, kept, "every write after a canceled transaction landed")
	assert.Equal(t, 0, undone, "every canceled transaction rolled back")
}

// slowDeadline takes a moment to answer Deadline, which a context derived
// from it asks after it has set its own. It stands for a goroutine that loses
// its processor there.
type slowDeadline struct{ context.Context }

func (c slowDeadline) Deadline() (time.Time, bool) {
	time.Sleep(20 * time.Millisecond)
	return c.Context.Deadline()
}

// fullPool is a pool with every connection in use.
type fullPool struct{}

func (fullPool) Stats() sql.DBStats { return sql.DBStats{MaxOpenConnections: 1, InUse: 1} }

// The wait is measured from before its deadline is set, so one the bound
// ended reads as the bound or longer however late the goroutine runs.
func TestAwaitPool_ARefusedWaitIsNeverShorterThanItsBound(t *testing.T) {
	const bound = 50 * time.Millisecond
	ctx, _ := engine.WithAcquireScope(context.Background(), bound)
	db.TakeAcquireWaits()
	_, err := db.AwaitPool(slowDeadline{ctx}, fullPool{}, func(ctx context.Context) (struct{}, error) {
		<-ctx.Done()
		return struct{}{}, ctx.Err()
	})
	require.ErrorIs(t, err, core.ErrDatabaseBusy)
	w := db.TakeAcquireWaits()
	assert.Equal(t, int64(1), w.Ended)
	assert.GreaterOrEqual(t, w.Shortest, bound)
}
