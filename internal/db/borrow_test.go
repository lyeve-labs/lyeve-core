//go:build !mutest

package db_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/sqlx"
)

// eachPool runs fn on a pool of each dialect the run covers.
func eachPool(t *testing.T, fn func(t *testing.T, pool db.DB)) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	for name, open := range map[string]func(*testing.T) db.DB{
		"postgres": testdb.Postgres, "mysql": testdb.MySQL, "mssql": testdb.MSSQL,
	} {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("CI_DIALECT is not %s", name)
			}
			fn(t, open(t))
		})
	}
}

// borrowable reports whether the request on ctx would lend its connection to
// a caller in tenant now.
func borrowable(ctx context.Context, tenant string) bool {
	_, giveBack, ok := db.BorrowTenantConn(ctx, tenant)
	if ok {
		giveBack()
	}
	return ok
}

// The tenant a connection is lent to is the one it was scoped to, which the
// first query on it decides.
func TestBorrowTenantConn_GoesByTheScopeOfTheConnection(t *testing.T) {
	eachPool(t, func(t *testing.T, pool db.DB) {
		ctx := core.WithTenantID(context.Background(), "borrow_mine")
		scope, space := "SELECT DB_NAME()", "DATABASE"
		tenancy := db.NewMSSQLDatabaseTenancy(core.TenantIDFromCtx, db.DatabaseNameOf(pool))
		switch pool.Engine() {
		case "postgres":
			scope, space = "SHOW search_path", "SCHEMA"
			tenancy = db.NewPostgresSchemaTenancy(core.TenantIDFromCtx)
		case "mysql":
			scope = "SELECT DATABASE()"
			tenancy = db.NewMySQLDatabaseTenancy(core.TenantIDFromCtx, db.DatabaseNameOf(pool))
		}
		mine, other := testdb.Tenant("borrow_mine"), testdb.Tenant("borrow_other")
		for _, tenant := range []string{mine, other} {
			name := sqlx.TenantSchemaName(tenant)
			if space == "SCHEMA" {
				_, err := pool.Exec(ctx, "CREATE SCHEMA "+name)
				require.NoError(t, err)
			} else {
				require.NoError(t, testdb.CreateDatabase(ctx, pool, name))
			}
			t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP "+space+" "+name) })
		}

		lc := db.NewLazyTenantConn(pool.SQLDB(), tenancy)
		t.Cleanup(func() { lc.Release("") })
		ctx = db.WithLazyTenantConn(ctx, lc)
		_, err := pool.Exec(core.WithTenantID(ctx, other), `SELECT 1`)
		require.NoError(t, err)

		assert.False(t, borrowable(ctx, mine))
		lent, giveBack, ok := db.BorrowTenantConn(ctx, other)
		require.True(t, ok)
		defer giveBack()
		row, err := pool.QueryRow(lent, scope)
		require.NoError(t, err)
		var in string
		require.NoError(t, row.Scan(&in))
		assert.Contains(t, in, sqlx.TenantSchemaName(other))
	})
}

// Asking whether a connection is idle waits for the statement on it. The
// request does not wait along.
func TestBorrowTenantConn_DoesNotHoldTheRequestWhileItAsks(t *testing.T) {
	eachPool(t, func(t *testing.T, pool db.DB) {
		lc := db.NewLazyTenantConn(pool.SQLDB(), &noopTenancy{tenant: "acme"})
		t.Cleanup(func() { lc.Release("acme") })
		ctx := db.WithLazyTenantConn(context.Background(), lc)
		conn, err := lc.Acquire(ctx)
		require.NoError(t, err)

		shortest := time.Hour
		for range 5 {
			require.NoError(t, conn.Raw(func(any) error {
				asked := make(chan bool, 1)
				go func() { asked <- borrowable(ctx, "acme") }()
				time.Sleep(20 * time.Millisecond)
				start := time.Now()
				lc.Acquired()
				shortest = min(shortest, time.Since(start))
				assert.False(t, <-asked)
				return nil
			}))
		}
		assert.Less(t, shortest, 20*time.Millisecond)
	})
}

// A statement that comes and goes while the connection is asked may leave a
// result open on it, so the answer no longer holds.
func TestBorrowTenantConn_AStatementComesWhileItAsks(t *testing.T) {
	eachPool(t, func(t *testing.T, pool db.DB) {
		lc := db.NewLazyTenantConn(pool.SQLDB(), &noopTenancy{tenant: "acme"})
		t.Cleanup(func() { lc.Release("acme") })
		ctx := db.WithLazyTenantConn(context.Background(), lc)
		conn, err := lc.Acquire(ctx)
		require.NoError(t, err)

		asked := make(chan bool, 1)
		require.NoError(t, conn.Raw(func(any) error {
			go func() { asked <- borrowable(ctx, "acme") }()
			time.Sleep(20 * time.Millisecond)
			_, pin, err := db.TenantConnForStatement(ctx)
			db.StatementSent(pin)
			return err
		}))
		assert.False(t, <-asked)
		assert.True(t, borrowable(ctx, "acme"))
	})
}

// Whoever borrows while the request ends gets a connection the request still
// held, and nothing is lent or left behind once it has ended.
func TestBorrowTenantConn_WhileTheRequestEnds(t *testing.T) {
	eachPool(t, func(t *testing.T, pool db.DB) {
		for range 100 {
			lc := db.NewLazyTenantConn(pool.SQLDB(), &slowReset{noopTenancy{tenant: "acme"}})
			ctx := db.WithLazyTenantConn(context.Background(), lc)
			_, err := lc.Acquire(ctx)
			require.NoError(t, err)

			ended := make(chan struct{})
			go func() { lc.Release("acme"); close(ended) }()
			for range 3 {
				lent, _, ok := db.BorrowTenantConn(ctx, "acme")
				if !ok {
					continue
				}
				<-ended
				_, err := pool.Exec(lent, `SELECT 1`)
				require.ErrorIs(t, err, sql.ErrConnDone, "a loan outlived the request")
			}
			<-ended
			_, err = lc.Acquire(ctx)
			require.ErrorIs(t, err, sql.ErrConnDone)
		}
		assert.Eventually(t, func() bool { return pool.Stats().InUse == 0 }, 3*time.Second, 5*time.Millisecond)
	})
}

// slowReset leaves a gap between the end of a request and the return of its
// connection for a borrow to land in.
type slowReset struct{ noopTenancy }

func (s *slowReset) Reset(context.Context, *sql.Conn) error {
	time.Sleep(time.Millisecond)
	return nil
}

// A statement that was handed the connection and has not sent anything yet has
// left nothing open on it, so the connection still looks idle.
func TestBorrowTenantConn_WaitsForAStatementHandedTheConnection(t *testing.T) {
	eachPool(t, func(t *testing.T, pool db.DB) {
		lc := db.NewLazyTenantConn(pool.SQLDB(), &noopTenancy{tenant: "acme"})
		t.Cleanup(func() { lc.Release("acme") })
		ctx := db.WithLazyTenantConn(context.Background(), lc)

		assert.False(t, borrowable(ctx, "acme"), "a request that holds no connection has none to lend")
		_, pin, err := db.TenantConnForStatement(ctx)
		require.NoError(t, err)
		assert.False(t, borrowable(ctx, "acme"))
		db.StatementSent(pin)
		assert.True(t, borrowable(ctx, "acme"))
		assert.False(t, borrowable(ctx, ""))
		assert.False(t, borrowable(ctx, "other"))
	})
}

// Every way to query on the request's connection leaves it free to lend once
// the query is over, a failed one included.
func TestBorrowTenantConn_AfterEachKindOfQuery(t *testing.T) {
	eachPool(t, func(t *testing.T, pool db.DB) {
		lc := db.NewLazyTenantConn(pool.SQLDB(), &noopTenancy{tenant: "acme"})
		t.Cleanup(func() { lc.Release("acme") })
		ctx := db.WithLazyTenantConn(context.Background(), lc)
		nothing := func(context.Context) error { return nil }

		for name, query := range map[string]func() error{
			"exec":         func() error { _, err := pool.Exec(ctx, `SELECT 1`); return err },
			"failed exec":  func() error { _, err := pool.Exec(ctx, `SELECT nope`); assert.Error(t, err); return nil },
			"serialized":   func() error { return db.SerializeWrite(ctx, pool, "borrow", nothing) },
			"several":      func() error { return db.WriteInTransaction(ctx, pool, nothing) },
			"query":        func() error { rows, err := pool.Query(ctx, `SELECT 1`); require.NoError(t, err); return rows.Close() },
			"failed query": func() error { _, err := pool.Query(ctx, `SELECT nope`); assert.Error(t, err); return nil }, //nolint:rowserrcheck,sqlclosecheck // it returns no rows
			"prepared query row": func() error {
				row, err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM sys_users WHERE email = $1`, "nobody")
				require.NoError(t, err)
				var n int
				return row.Scan(&n)
			},
			"query row": func() error {
				row, err := pool.QueryRow(ctx, `SELECT 1`)
				require.NoError(t, err)
				var n int
				return row.Scan(&n)
			},
			"transaction": func() error {
				tx, err := pool.Begin(ctx)
				require.NoError(t, err)
				return tx.Commit()
			},
			"read only": func() error {
				ro, err := pool.QuerierRO(ctx)
				require.NoError(t, err)
				row, err := ro.QueryRow(ctx, `SELECT 1`)
				require.NoError(t, err)
				var n int
				return row.Scan(&n)
			},
		} {
			require.NoError(t, query(), name)
			assert.True(t, borrowable(ctx, "acme"), name)
		}
	})
}
