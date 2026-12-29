//go:build !short && !mutest

package enginehost

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	mw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/sqlx"
)

const (
	reusePoolSize = 4
	// reuseTenant is the implicit tenant, which lives in the engine's own
	// database on every dialect, so the tests create no schema for it.
	reuseTenant = "default"
)

// reuseRig serves requests of reuseTenant through the engine's tenancy
// middleware, on a pool of reusePoolSize connections.
type reuseRig struct {
	pool db.DB
	host *engineHost
}

func newReuseRig(t *testing.T, pool db.DB) *reuseRig {
	t.Helper()
	return &reuseRig{pool: pool, host: &engineHost{cfg: &config.Config{MultiTenant: true}, pool: pool}}
}

// onEachDialect runs fn on every dialect the run covers.
func onEachDialect(t *testing.T, fn func(t *testing.T, rig *reuseRig)) {
	t.Helper()
	for _, d := range []struct {
		name string
		pool func(*testing.T, int) db.DB
	}{
		{"postgres", testdb.PostgresWithMaxConns},
		{"mysql", testdb.MySQLWithMaxConns},
		{"mssql", testdb.MSSQLWithMaxConns},
	} {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("CI_DIALECT is not %s", d.name)
			}
			fn(t, newReuseRig(t, d.pool(t, reusePoolSize)))
		})
	}
}

// serve runs handler as one request of reuseTenant and returns once it has.
func (rig *reuseRig) serve(ctx context.Context, handler func(ctx context.Context)) {
	rig.serveAs(ctx, reuseTenant, handler)
}

// serveAs is serve for a request of tenant.
func (rig *reuseRig) serveAs(ctx context.Context, tenant string, handler func(ctx context.Context)) {
	var tenancy db.Tenancy
	switch rig.pool.Engine() {
	case "mysql":
		tenancy = db.NewMySQLDatabaseTenancy(mw.TenantIDFromContext, db.DatabaseNameOf(rig.pool))
	case "mssql":
		tenancy = db.NewMSSQLDatabaseTenancy(mw.TenantIDFromContext, db.DatabaseNameOf(rig.pool))
	default:
		tenancy = db.NewPostgresSchemaTenancy(mw.TenantIDFromContext)
	}
	chain := mw.TenantHeader(true)(mw.TenancyConn(rig.pool, tenancy)(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { handler(r.Context()) })))
	claims := &auth.Claims{TenantID: tenant, Roles: []string{"admin"}}
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(context.WithValue(ctx, auth.ClaimsKey, claims))
	chain.ServeHTTP(httptest.NewRecorder(), req)
}

// session names the server session a query on ctx runs in.
func (rig *reuseRig) session(ctx context.Context) (int, error) {
	q := "SELECT pg_backend_pid()"
	switch rig.pool.Engine() {
	case "mysql":
		q = "SELECT CONNECTION_ID()"
	case "mssql":
		q = "SELECT @@SPID"
	}
	row, err := rig.pool.QueryRow(ctx, q)
	if err != nil {
		return 0, err
	}
	var id int
	return id, row.Scan(&id)
}

func (rig *reuseRig) mustSession(t *testing.T, ctx context.Context) int {
	t.Helper()
	id, err := rig.session(ctx)
	require.NoError(t, err)
	return id
}

// tenantWithSpace creates a tenant that has a schema or database of its own.
func (rig *reuseRig) tenantWithSpace(t *testing.T, prefix string) string {
	t.Helper()
	tenant := testdb.Tenant(prefix)
	name, space := sqlx.TenantSchemaName(tenant), "DATABASE"
	if rig.pool.Engine() == "postgres" {
		space = "SCHEMA"
	}
	if space == "SCHEMA" {
		_, err := rig.pool.Exec(context.Background(), "CREATE SCHEMA "+name)
		require.NoError(t, err)
	} else {
		require.NoError(t, testdb.CreateDatabase(context.Background(), rig.pool, name))
	}
	t.Cleanup(func() { _, _ = rig.pool.Exec(context.Background(), "DROP "+space+" "+name) })
	return tenant
}

// scopeOf names the schemas or the database a query on ctx reads.
func (rig *reuseRig) scopeOf(t *testing.T, ctx context.Context) string {
	t.Helper()
	q := "SHOW search_path"
	switch rig.pool.Engine() {
	case "mysql":
		q = "SELECT DATABASE()"
	case "mssql":
		q = "SELECT DB_NAME()"
	}
	row, err := rig.pool.QueryRow(ctx, q)
	require.NoError(t, err)
	var scope string
	require.NoError(t, row.Scan(&scope))
	return scope
}

func (rig *reuseRig) count(t *testing.T, value string) int {
	t.Helper()
	row, err := rig.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM reuse_probe WHERE v = $1`, value)
	require.NoError(t, err)
	var n int
	require.NoError(t, row.Scan(&n))
	return n
}

func (rig *reuseRig) createProbe(t *testing.T) {
	t.Helper()
	_, err := rig.pool.Exec(context.Background(), `CREATE TABLE reuse_probe (v VARCHAR(20) NOT NULL)`)
	require.NoError(t, err)
}

func (rig *reuseRig) requirePoolFree(t *testing.T) {
	t.Helper()
	assert.Eventually(t, func() bool { return rig.pool.Stats().InUse == 0 }, 3*time.Second, 5*time.Millisecond,
		"a connection never went back to the pool")
}

// A pool's worth of requests each hold their own connection when a plugin in
// each asks for a tenant connection. None of them can give one back, so an
// acquire that goes to the pool waits until its deadline.
func TestAcquireTenantConn_APoolOfRequestsHoldingConnectionsIsServed(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		const requests = 3 * reusePoolSize

		var pinned, refused atomic.Int64
		full := make(chan struct{})
		var wg sync.WaitGroup
		for range requests {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				rig.serve(ctx, func(ctx context.Context) {
					if _, err := rig.session(ctx); err != nil {
						t.Errorf("read on the request: %v", err)
						return
					}
					if pinned.Add(1) == reusePoolSize {
						close(full)
					}
					<-full
					actx, stop := context.WithTimeout(ctx, 2*time.Second)
					defer stop()
					tctx, release, err := rig.host.AcquireTenantConn(actx, reuseTenant)
					if err != nil {
						refused.Add(1)
						return
					}
					defer release()
					if _, err := rig.session(tctx); err != nil {
						t.Errorf("read on the acquired connection: %v", err)
					}
				})
			})
		}
		wg.Wait()
		assert.Zero(t, refused.Load(), "acquires that waited for the pool until their deadline")
		rig.requirePoolFree(t)
	})
}

// The plugin gets the request's connection and the request reads on after the
// release.
func TestAcquireTenantConn_LendsTheRequestsConnection(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.serve(context.Background(), func(ctx context.Context) {
			own := rig.mustSession(t, ctx)
			tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			assert.Equal(t, own, rig.mustSession(t, tctx))
			release()
			release()
			assert.Equal(t, own, rig.mustSession(t, ctx), "the request lost its connection")
			assert.Equal(t, 1, rig.pool.Stats().InUse)
			_, err = rig.session(tctx)
			assert.Error(t, err, "the released context still reaches a connection")
		})
		rig.requirePoolFree(t)
	})
}

func TestAcquireTenantConn_AnotherTenantGetsItsOwnConnection(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		other := rig.tenantWithSpace(t, "other")
		rig.serve(context.Background(), func(ctx context.Context) {
			own := rig.mustSession(t, ctx)
			tctx, release, err := rig.host.AcquireTenantConn(ctx, other)
			require.NoError(t, err)
			defer release()
			assert.NotEqual(t, own, rig.mustSession(t, tctx))
			assert.Contains(t, rig.scopeOf(t, tctx), sqlx.TenantSchemaName(other))
			assert.NotContains(t, rig.scopeOf(t, ctx), sqlx.TenantSchemaName(other))
		})
		rig.requirePoolFree(t)
	})
}

// The request's first query names another tenant on its context, as an audit
// record does. The request's connection is scoped to the request's tenant all
// the same, and each acquire reads the tenant it asked for.
func TestAcquireTenantConn_AFirstQueryUnderAnotherTenant(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		mine, other := rig.tenantWithSpace(t, "mine"), rig.tenantWithSpace(t, "other")
		rig.serveAs(context.Background(), mine, func(ctx context.Context) {
			own := rig.mustSession(t, core.WithTenantID(ctx, other))
			for tenant, lent := range map[string]bool{mine: true, other: false} {
				tctx, release, err := rig.host.AcquireTenantConn(ctx, tenant)
				require.NoError(t, err)
				assert.Contains(t, rig.scopeOf(t, tctx), sqlx.TenantSchemaName(tenant))
				assert.Equal(t, lent, rig.mustSession(t, tctx) == own, tenant)
				release()

				dctx, end := engine.DetachOnHeldConn(core.WithTenantID(ctx, tenant))
				assert.Equal(t, lent, rig.mustSession(t, dctx) == own, tenant)
				end()
			}
		})
		rig.requirePoolFree(t)
	})
}

// A connection AcquireTenantConn took is out on loan when a query on its
// context names another tenant and takes a second one. The work keeps the
// tenant it acquired, and so does whoever borrows from it next.
func TestAcquireTenantConn_AReplacementKeepsTheTenant(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		mine, other := rig.tenantWithSpace(t, "mine"), rig.tenantWithSpace(t, "other")
		tctx, release, err := rig.host.AcquireTenantConn(context.Background(), mine)
		require.NoError(t, err)
		_, end, err := rig.host.AcquireTenantConn(tctx, mine)
		require.NoError(t, err)
		rig.mustSession(t, core.WithTenantID(tctx, other))
		assert.Contains(t, rig.scopeOf(t, tctx), sqlx.TenantSchemaName(mine))
		end()

		nested, end, err := rig.host.AcquireTenantConn(tctx, mine)
		require.NoError(t, err)
		assert.Contains(t, rig.scopeOf(t, nested), sqlx.TenantSchemaName(mine))
		end()
		release()
		rig.requirePoolFree(t)
	})
}

// A hook's own session takes the tenant of the first query made on it, which
// need not be the one the hook was started under.
func TestAcquireTenantConn_OnAHookSessionScopedToAnotherTenant(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		mine, other := rig.tenantWithSpace(t, "mine"), rig.tenantWithSpace(t, "other")
		tctx, release, err := rig.host.AcquireTenantConn(context.Background(), mine)
		require.NoError(t, err)
		hook, done := engine.DetachTask(tctx)
		rig.mustSession(t, core.WithTenantID(hook, other))
		nested, end, err := rig.host.AcquireTenantConn(hook, mine)
		require.NoError(t, err)
		assert.Contains(t, rig.scopeOf(t, nested), sqlx.TenantSchemaName(mine))
		end()
		done()
		release()
		rig.requirePoolFree(t)
	})
}

// A query that found no connection while the request's was lent fails alone.
func TestAcquireTenantConn_AFailedReplacementDoesNotFailTheRequest(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.serve(context.Background(), func(ctx context.Context) {
			own := rig.mustSession(t, ctx)
			_, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			var taken []*sql.Conn
			for range reusePoolSize - 1 {
				conn, err := rig.pool.Conn(context.Background())
				require.NoError(t, err)
				taken = append(taken, conn)
			}
			short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			_, err = rig.session(short)
			stop()
			require.ErrorIs(t, err, context.DeadlineExceeded)

			release()
			used, err := rig.session(ctx)
			require.NoError(t, err)
			assert.Equal(t, own, used)
			for _, conn := range taken {
				require.NoError(t, conn.Close())
			}
		})
		rig.requirePoolFree(t)
	})
}

// A plugin's transaction at another isolation level changes nothing for the
// request. SQL Server keeps the level on the session after the commit.
func TestAcquireTenantConn_TheRequestKeepsItsIsolationLevel(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		level := func(ctx context.Context) (level string) {
			q := "SHOW transaction_isolation"
			switch rig.pool.Engine() {
			case "mysql":
				q = "SELECT @@transaction_isolation"
			case "mssql":
				q = "SELECT CAST(transaction_isolation_level AS VARCHAR(10)) FROM sys.dm_exec_sessions WHERE session_id = @@SPID"
			}
			row, err := rig.pool.QueryRow(ctx, q)
			require.NoError(t, err)
			require.NoError(t, row.Scan(&level))
			return level
		}
		isolated, ok := rig.pool.(interface {
			BeginIsolated(context.Context, sql.IsolationLevel) (*sql.Tx, error)
		})
		require.True(t, ok)
		commit := func(ctx context.Context) {
			tx, err := isolated.BeginIsolated(ctx, sql.LevelSerializable)
			require.NoError(t, err)
			require.NoError(t, tx.Commit())
		}
		rig.serve(context.Background(), func(ctx context.Context) {
			before := level(ctx)
			tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			commit(tctx)
			release()
			assert.Equal(t, before, level(ctx), "the request inherited the plugin's level")

			// The other way round, the plugin does not get the request's.
			commit(ctx)
			tctx, release, err = rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			assert.Equal(t, before, level(tctx), "the plugin inherited the request's level")
			release()
		})
		rig.requirePoolFree(t)
	})
}

// A plugin's write made while the handler's transaction is open stays when
// that transaction rolls back.
func TestAcquireTenantConn_StaysOutOfTheHandlersTransaction(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		rig.serve(context.Background(), func(ctx context.Context) {
			tx, err := rig.pool.Begin(ctx)
			require.NoError(t, err)
			_, err = tx.ExecContext(ctx, `INSERT INTO reuse_probe (v) VALUES ('handler')`)
			require.NoError(t, err)

			tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			_, err = rig.pool.Exec(tctx, `INSERT INTO reuse_probe (v) VALUES ('plugin')`)
			require.NoError(t, err)
			release()
			require.NoError(t, tx.Rollback())
		})
		assert.Equal(t, 0, rig.count(t, "handler"))
		assert.Equal(t, 1, rig.count(t, "plugin"))
		rig.requirePoolFree(t)
	})
}

// A statement of the handler's transaction that waits on a row the plugin
// locked would never end if the plugin's acquire waited for it.
func TestAcquireTenantConn_DoesNotWaitForAStatementInProgress(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		bg := context.Background()
		_, err := rig.pool.Exec(bg, `INSERT INTO reuse_probe (v) VALUES ('locked')`)
		require.NoError(t, err)
		waiting := `SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()`
		switch rig.pool.Engine() {
		case "mysql":
			waiting = `SELECT COUNT(*) FROM performance_schema.data_locks WHERE object_schema = DATABASE() AND lock_status = 'WAITING'`
		case "mssql":
			waiting = `SELECT COUNT(*) FROM sys.dm_exec_requests WHERE wait_type LIKE 'LCK%' AND database_id = DB_ID()`
		}

		rig.serve(bg, func(ctx context.Context) {
			locker, err := rig.pool.Begin(bg)
			require.NoError(t, err)
			_, err = locker.ExecContext(bg, `UPDATE reuse_probe SET v = v`)
			require.NoError(t, err)

			tx, err := rig.pool.Begin(ctx)
			require.NoError(t, err)
			blocked := make(chan error, 1)
			go func() {
				_, err := tx.ExecContext(ctx, `UPDATE reuse_probe SET v = v`)
				blocked <- err
			}()
			require.Eventually(t, func() bool {
				row, err := rig.pool.QueryRow(bg, waiting)
				var n int
				return err == nil && row.Scan(&n) == nil && n == 1
			}, 5*time.Second, 10*time.Millisecond)

			actx, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			_, release, err := rig.host.AcquireTenantConn(actx, reuseTenant)
			require.NoError(t, err)
			release()
			require.NoError(t, locker.Rollback())
			require.NoError(t, <-blocked)
			require.NoError(t, tx.Rollback())
		})
		rig.requirePoolFree(t)
	})
}

// A result not read to its end keeps its connection, whether the driver ran
// the query as text or as a prepared statement.
func TestAcquireTenantConn_LeavesAnUnreadResultAlone(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		_, err := rig.pool.Exec(context.Background(), `INSERT INTO reuse_probe (v) VALUES ('a'), ('b'), ('c')`)
		require.NoError(t, err)
		acquire := func(ctx context.Context) int {
			tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			defer release()
			return rig.mustSession(t, tctx)
		}
		for name, q := range map[string]struct {
			sql  string
			args []any
		}{
			"text":     {sql: `SELECT v FROM reuse_probe`},
			"prepared": {sql: `SELECT v FROM reuse_probe WHERE v <> $1`, args: []any{"none"}},
		} {
			rig.serve(context.Background(), func(ctx context.Context) {
				own := rig.mustSession(t, ctx)
				rows, err := rig.pool.Query(ctx, q.sql, q.args...)
				require.NoError(t, err, name)
				require.True(t, rows.Next(), name)
				assert.NotEqual(t, own, acquire(ctx), name)
				read := 1
				for rows.Next() {
					read++
				}
				require.NoError(t, rows.Err(), name)
				require.NoError(t, rows.Close(), name)
				assert.Equal(t, 3, read, name)
				assert.Equal(t, own, acquire(ctx), "%s: the result was read and closed", name)

				row, err := rig.pool.QueryRow(ctx, q.sql, q.args...)
				require.NoError(t, err, name)
				assert.NotEqual(t, own, acquire(ctx), name)
				var v string
				require.NoError(t, row.Scan(&v), "%s: the acquire read over a row not scanned yet", name)
				assert.Equal(t, own, acquire(ctx), "%s: the row was scanned", name)
			})
		}
		rig.requirePoolFree(t)
	})
}

// A stream keeps its request's connection for as long as it is open. Each
// acquire it makes runs on that one, so it never holds two.
func TestAcquireTenantConn_AStreamHoldsOneConnection(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.serve(context.Background(), func(ctx context.Context) {
			own := rig.mustSession(t, ctx)
			for range 5 {
				tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
				require.NoError(t, err)
				assert.Equal(t, own, rig.mustSession(t, tctx))
				assert.Equal(t, 1, rig.pool.Stats().InUse)

				// A plugin that calls another gets the same treatment.
				nested, end, err := rig.host.AcquireTenantConn(tctx, reuseTenant)
				require.NoError(t, err)
				assert.Equal(t, own, rig.mustSession(t, nested))
				end()
				release()
			}
		})
		rig.requirePoolFree(t)
	})
}

// While the connection is lent, the request's own reads take another, and
// whichever comes back second goes to the pool.
func TestAcquireTenantConn_TheRequestReadsOnWhileItsConnectionIsLent(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.serve(context.Background(), func(ctx context.Context) {
			own := rig.mustSession(t, ctx)
			tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			tx, err := rig.pool.Begin(tctx)
			require.NoError(t, err)

			assert.NotEqual(t, own, rig.mustSession(t, ctx))
			require.NoError(t, tx.Commit())
			release()
			rig.mustSession(t, ctx)
			assert.Eventually(t, func() bool { return rig.pool.Stats().InUse == 1 }, 3*time.Second, 5*time.Millisecond)
		})
		rig.requirePoolFree(t)
	})
}

// A plugin that releases with its transaction still open does not hand that
// transaction to the request.
func TestAcquireTenantConn_AnOpenTransactionDoesNotComeBackToTheRequest(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		rig.serve(context.Background(), func(ctx context.Context) {
			rig.mustSession(t, ctx)
			tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
			require.NoError(t, err)
			txCtx, cancel := context.WithCancel(tctx)
			_, err = rig.pool.Begin(txCtx)
			require.NoError(t, err)
			released := make(chan struct{})
			go func() { release(); close(released) }()

			assert.Never(t, func() bool {
				select {
				case <-released:
					return true
				default:
					return false
				}
			}, 300*time.Millisecond, 50*time.Millisecond, "the release did not wait for the transaction")
			_, err = rig.pool.Exec(ctx, `INSERT INTO reuse_probe (v) VALUES ('handler')`)
			require.NoError(t, err)
			cancel()
			<-released
		})
		assert.Equal(t, 1, rig.count(t, "handler"), "the request's write was undone with the plugin's transaction")
		rig.requirePoolFree(t)
	})
}

// A loan ends with its request, whether or not the plugin released it, though
// it left a transaction open or lent the connection on. The release that
// comes late does nothing.
func TestAcquireTenantConn_ALoanEndsWithTheRequest(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		for name, leave := range map[string]func(ctx context.Context) context.Context{
			"idle": func(ctx context.Context) context.Context { return ctx },
			"transaction": func(ctx context.Context) context.Context {
				tx, err := rig.pool.Begin(ctx)
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, `INSERT INTO reuse_probe (v) VALUES ('late')`)
				require.NoError(t, err)
				return ctx
			},
			"lent on": func(ctx context.Context) context.Context {
				nested, _, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
				require.NoError(t, err)
				return nested
			},
		} {
			var release func()
			var rctx, lent, last context.Context
			sctx, answered := context.WithCancel(context.Background())
			rig.serve(sctx, func(ctx context.Context) {
				rig.mustSession(t, ctx)
				var err error
				rctx = ctx
				lent, release, err = rig.host.AcquireTenantConn(ctx, reuseTenant)
				require.NoError(t, err)
				last = leave(lent)
			})
			for _, ctx := range []context.Context{rctx, lent, last} {
				_, err := rig.session(ctx)
				require.ErrorIs(t, err, sql.ErrConnDone, name)
			}
			answered() // as the server does once the handler returned
			rig.requirePoolFree(t)
			release()
		}
		assert.Zero(t, rig.count(t, "late"))
	})
}

// The handler and plugins work at once on one request. Every handler write
// lands, though each plugin transaction around it rolls back.
func TestAcquireTenantConn_TheHandlerAndPluginsAtOnce(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		const rounds = 200
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		rig.serve(ctx, func(ctx context.Context) {
			rig.mustSession(t, ctx)
			var wg sync.WaitGroup
			wg.Go(func() {
				for range rounds {
					if _, err := rig.pool.Exec(ctx, `INSERT INTO reuse_probe (v) VALUES ('handler')`); err != nil {
						t.Errorf("handler write: %v", err)
					}
				}
			})
			for range 2 {
				wg.Go(func() {
					for range rounds {
						tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
						if err != nil {
							t.Errorf("acquire: %v", err)
							continue
						}
						tx, err := rig.pool.Begin(tctx)
						if err == nil {
							_, err = tx.ExecContext(tctx, `INSERT INTO reuse_probe (v) VALUES ('plugin')`)
							_ = tx.Rollback()
						}
						if err != nil {
							t.Errorf("plugin transaction: %v", err)
						}
						release()
					}
				})
			}
			wg.Wait()
		})
		assert.Equal(t, rounds, rig.count(t, "handler"))
		assert.Equal(t, 0, rig.count(t, "plugin"))
		rig.requirePoolFree(t)
	})
}

// Work with no request of its own holds the connection it acquired the same
// way, so a plugin it calls borrows that one.
func TestAcquireTenantConn_LendsAConnectionItTook(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		tctx, release, err := rig.host.AcquireTenantConn(context.Background(), reuseTenant)
		require.NoError(t, err)
		own := rig.mustSession(t, tctx)
		nested, end, err := rig.host.AcquireTenantConn(tctx, reuseTenant)
		require.NoError(t, err)
		assert.Equal(t, own, rig.mustSession(t, nested))
		end()
		assert.Equal(t, own, rig.mustSession(t, tctx))
		release()
		rig.requirePoolFree(t)
	})
}

// What a serialized write runs after its commit borrows the connection the
// write ran on. On MySQL the write's lock is still on that session then, so
// it is not lent.
func TestAcquireTenantConn_AfterASerializedWriteCommits(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.serve(context.Background(), func(ctx context.Context) {
			own := rig.mustSession(t, ctx)
			ran := false
			err := db.SerializeWrite(ctx, rig.pool, "reuse", func(txCtx context.Context) error {
				core.AfterCommit(txCtx, func(ctx context.Context) {
					ran = true
					tctx, release, err := rig.host.AcquireTenantConn(ctx, reuseTenant)
					require.NoError(t, err)
					defer release()
					if rig.pool.Engine() != "mysql" {
						assert.Equal(t, own, rig.mustSession(t, tctx))
						return
					}
					assert.NotEqual(t, own, rig.mustSession(t, tctx))
					row, err := rig.pool.QueryRow(ctx, `SELECT COUNT(*) FROM performance_schema.metadata_locks WHERE object_type = 'USER LEVEL LOCK' AND object_schema IS NULL AND owner_thread_id = PS_CURRENT_THREAD_ID()`)
					require.NoError(t, err)
					var held int
					require.NoError(t, row.Scan(&held))
					assert.Equal(t, 1, held, "the lock came off before what runs after the commit")
				})
				return nil
			})
			require.NoError(t, err)
			assert.True(t, ran)
		})
		rig.requirePoolFree(t)
	})
}
