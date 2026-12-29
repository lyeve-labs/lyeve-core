package db_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// lockDialects names each dialect with the harness constructor that returns a
// fresh database and its DSN.
var lockDialects = []struct {
	name string
	open func(*testing.T) (db.DB, string)
}{
	{"postgres", testdb.PostgresWithDSN},
	{"mysql", testdb.MySQLWithDSN},
	{"mssql", testdb.MSSQLWithDSN},
}

// openLockConn mirrors Migrate's lock setup. Closing the returned func releases
// the advisory lock: sql.Conn.Close only returns the connection to its pool, so
// the session-scoped lock survives it and only the *sql.DB close drops it.
func openLockConn(t *testing.T, engine, dsn string) (*sql.Conn, func()) {
	t.Helper()
	pool, err := sql.Open(db.DriverNameFor(engine), db.DriverDSN(engine, dsn))
	require.NoError(t, err)
	conn, err := pool.Conn(context.Background())
	require.NoError(t, err)
	return conn, func() {
		_ = conn.Close()
		_ = pool.Close()
	}
}

// Two instances racing to migrate the same database is the normal case, not an
// edge case: a Deployment starts every replica at once. Treating a refused
// try-acquire as fatal would crash-loop every pod but one on first rollout, so
// the second caller must wait and then proceed.
func TestMigrationLock_SecondCallerWaitsThenProceeds(t *testing.T) {
	for _, d := range lockDialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("%s dialect not enabled", d.name)
			}
			_, dsn := d.open(t)
			engine := db.EngineFromDSN(dsn)
			require.Equal(t, d.name, engine, "the harness DSN must name its own engine")

			holder, releaseHolder := openLockConn(t, engine, dsn)
			require.NoError(t, db.WaitForMigrationLock(context.Background(), holder, engine),
				"the first caller should take the lock immediately")

			waiter, releaseWaiter := openLockConn(t, engine, dsn)
			defer releaseWaiter()

			var (
				wg      sync.WaitGroup
				waitErr error
				done    = make(chan struct{})
			)
			wg.Add(1)
			go func() {
				defer wg.Done()
				waitErr = db.WaitForMigrationLock(context.Background(), waiter, engine)
				close(done)
			}()

			// Hold past a poll interval so the waiter is demonstrably blocked
			// rather than winning a race.
			select {
			case <-done:
				releaseHolder()
				t.Fatal("waiter acquired the lock while it was still held")
			case <-time.After(2 * db.MigrationLockPoll):
			}

			releaseHolder()

			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("waiter never acquired the lock after release")
			}
			wg.Wait()
			require.NoError(t, waitErr, "the waiter must acquire the lock, not fail")
		})
	}
}

func TestMigrationLock_UnknownEngineDoesNotBlock(t *testing.T) {
	locked, err := db.TryMigrationLock(context.Background(), nil, "cockroach")
	require.NoError(t, err)
	require.True(t, locked, "an engine with no advisory lock must proceed, not hang")
}
