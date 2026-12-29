package plugin

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// lockDialects names each dialect with the harness constructor for a fresh
// database on it.
var lockDialects = []struct {
	name string
	open func(*testing.T) *sql.DB
}{
	{"postgres", func(t *testing.T) *sql.DB { return testdb.Postgres(t).SQLDB() }},
	{"mysql", func(t *testing.T) *sql.DB { return testdb.MySQL(t).SQLDB() }},
	{"mssql", func(t *testing.T) *sql.DB { return testdb.MSSQL(t).SQLDB() }},
}

// The lock is session-scoped and sql.Conn.Close only returns the connection to
// the pool, so without an explicit release the session keeps holding it. The
// next caller can then be handed that same pooled connection and wait out the
// full timeout against itself.
func TestMigrationLock_ReleasesSoTheNextCallerCanAcquire(t *testing.T) {
	for _, d := range lockDialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("%s dialect not enabled", d.name)
			}
			db, dialect := d.open(t), d.name
			// A single connection makes the pool hand the second caller the
			// very connection the first one used.
			db.SetMaxOpenConns(1)

			ctx := context.Background()
			for i := 0; i < 3; i++ {
				start := time.Now()
				release, err := acquireMigrationLock(ctx, db, dialect)
				require.NoErrorf(t, err, "acquire %d", i)
				require.Lessf(t, time.Since(start), 5*time.Second,
					"acquire %d waited on a lock nobody was holding", i)
				release()
			}
		})
	}
}

// A second holder must wait rather than proceed, or the serialization the
// migration loop depends on is not there.
func TestMigrationLock_IsExclusive(t *testing.T) {
	for _, d := range lockDialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("%s dialect not enabled", d.name)
			}
			db, dialect := d.open(t), d.name
			db.SetMaxOpenConns(4)
			ctx := context.Background()

			release, err := acquireMigrationLock(ctx, db, dialect)
			require.NoError(t, err)

			held := make(chan struct{})
			go func() {
				r2, err2 := acquireMigrationLock(ctx, db, dialect)
				if err2 == nil {
					r2()
				}
				close(held)
			}()

			select {
			case <-held:
				release()
				t.Fatal("second caller acquired while the lock was held")
			case <-time.After(3 * migrationLockPoll):
			}

			release()
			select {
			case <-held:
			case <-time.After(30 * time.Second):
				t.Fatal("second caller never acquired after release")
			}
		})
	}
}

func TestMigrationLock_UnknownDialectIsANoop(t *testing.T) {
	release, err := acquireMigrationLock(context.Background(), nil, "cockroach")
	require.NoError(t, err)
	require.NotNil(t, release)
	release()
}

// lockSQLFor and unlockSQLFor must key on the same resource or the release is
// a silent no-op.
func TestMigrationLock_LockAndUnlockAgreeOnDialects(t *testing.T) {
	for _, d := range []string{"postgres", "postgresql", "mysql", "mssql", "sqlserver"} {
		require.NotEmptyf(t, lockSQLFor(d, migrationLockName), "no lock statement for %s", d)
		require.NotEmptyf(t, unlockSQLFor(d, migrationLockName), "no unlock statement for %s", d)
		require.Containsf(t, lockSQLFor(d, "k"), "'k'", "the lock for %s does not name its key", d)
		require.Containsf(t, unlockSQLFor(d, "k"), "'k'", "the release for %s does not name its key", d)
	}
	require.Empty(t, lockSQLFor("cockroach", migrationLockName))
	require.Empty(t, unlockSQLFor("cockroach", migrationLockName))
}
