//go:build !short && !mutest

package enginehost

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// Requests holding the whole pool each record something in a hook. The record
// lands on the connection its request holds, though the client has left, and
// the request's terms do not follow it.
func TestDetachOnHeldConn_RunsOnTheConnectionTheRequestHolds(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		var pinned atomic.Int64
		full := make(chan struct{})
		var wg sync.WaitGroup
		for range reusePoolSize {
			wg.Go(func() {
				rctx, leave := context.WithCancel(context.Background())
				defer leave()
				rig.serve(rctx, func(ctx context.Context) {
					ctx, scope := engine.WithAcquireScope(ctx, 100*time.Millisecond)
					own, err := rig.session(ctx)
					if err != nil {
						t.Errorf("read on the request: %v", err)
					}
					if pinned.Add(1) == reusePoolSize {
						close(full)
					}
					<-full
					leave()
					dctx, release := engine.DetachOnHeldConn(ctx)
					dctx, stop := context.WithTimeout(dctx, 2*time.Second)
					defer stop()
					if _, err := rig.pool.Exec(dctx, `INSERT INTO reuse_probe (v) VALUES ('event')`); err != nil {
						t.Errorf("record: %v", err)
					}
					used, err := rig.session(dctx)
					if err != nil || used != own {
						t.Errorf("recorded in session %d, the request holds %d: %v", used, own, err)
					}
					assert.Equal(t, reuseTenant, core.TenantIDFromCtx(dctx))
					assert.Nil(t, engine.AcquireScopeFrom(dctx))
					release()
					if _, err := rig.session(dctx); err == nil {
						t.Error("the released context still reaches a connection")
					}
					assert.False(t, scope.Refused())
				})
			})
		}
		wg.Wait()
		assert.Equal(t, reusePoolSize, rig.count(t, "event"))
		rig.requirePoolFree(t)
	})
}

// A request that holds no connection meets a full pool. A record made on its
// own context is refused at the scope's bound and refuses every later read of
// the request. One made on the detached context waits on its own terms and
// leaves the request as it was.
func TestDetachOnHeldConn_WithNoneHeldLeavesTheRequestUnrefused(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		const bound = 100 * time.Millisecond
		insert := `INSERT INTO reuse_probe (v) VALUES ('event')`
		fill := func() (free func()) {
			var conns []*sql.Conn
			for range reusePoolSize {
				conn, err := rig.pool.Conn(context.Background())
				require.NoError(t, err)
				conns = append(conns, conn)
			}
			return func() {
				for _, conn := range conns {
					_ = conn.Close()
				}
			}
		}

		rig.serve(context.Background(), func(ctx context.Context) {
			ctx, scope := engine.WithAcquireScope(ctx, bound)
			free := fill()
			defer free()
			_, err := rig.pool.Exec(context.WithoutCancel(ctx), insert)
			require.ErrorIs(t, err, core.ErrDatabaseBusy)
			require.True(t, scope.Refused(), "the fault this helper avoids")
		})

		rig.serve(context.Background(), func(ctx context.Context) {
			ctx, scope := engine.WithAcquireScope(ctx, bound)
			free := fill()
			dctx, release := engine.DetachOnHeldConn(ctx)
			defer release()
			assert.Equal(t, reuseTenant, core.TenantIDFromCtx(dctx))

			short, stop := context.WithTimeout(dctx, 3*bound)
			_, err := rig.pool.Exec(short, insert)
			stop()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.False(t, scope.Refused(), "the record's wait refused the request")

			time.AfterFunc(3*bound, free)
			long, stop := context.WithTimeout(dctx, 10*time.Second)
			defer stop()
			_, err = rig.pool.Exec(long, insert)
			require.NoError(t, err)
			assert.Nil(t, db.TenantConn(ctx), "the record took the request's connection")
			rig.mustSession(t, ctx)
		})
		assert.Equal(t, 1, rig.count(t, "event"))
		rig.requirePoolFree(t)
	})
}

// A record made while the request is in a transaction stays when that
// transaction rolls back.
func TestDetachOnHeldConn_StaysOutOfAnOpenTransaction(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		rig.serve(context.Background(), func(ctx context.Context) {
			tx, err := rig.pool.Begin(ctx)
			require.NoError(t, err)
			dctx, release := engine.DetachOnHeldConn(ctx)
			_, err = rig.pool.Exec(dctx, `INSERT INTO reuse_probe (v) VALUES ('event')`)
			require.NoError(t, err)
			release()
			require.NoError(t, tx.Rollback())
		})
		assert.Equal(t, 1, rig.count(t, "event"))
		rig.requirePoolFree(t)
	})
}

// Work detached inside a serialized write commits on its own: it stays when
// the write rolls back, whether or not a request's session is on the context.
func TestDetachOnHeldConn_StaysOutOfASerializedWrite(t *testing.T) {
	detachers := map[string]func(context.Context) (context.Context, func()){
		"DetachOnHeldConn": engine.DetachOnHeldConn,
		"DetachTask":       engine.DetachTask,
		"Detach":           func(ctx context.Context) (context.Context, func()) { return engine.Detach(ctx), func() {} },
	}
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		writes := map[string]func(context.Context, func(context.Context) error) error{
			"transaction": func(ctx context.Context, fn func(context.Context) error) error {
				return db.WriteInTransaction(ctx, rig.pool, fn)
			},
			"lock": func(ctx context.Context, fn func(context.Context) error) error {
				return db.SerializeWrite(ctx, rig.pool, "detach-probe", fn)
			},
		}
		callers := map[string]func(context.Context, func(context.Context)){
			"request":    rig.serve,
			"no session": func(ctx context.Context, fn func(context.Context)) { fn(ctx) },
		}
		undo := errors.New("undo the write")
		want := 0
		for detacher, detach := range detachers {
			for kind, write := range writes {
				for caller, run := range callers {
					name := detacher + ", " + kind + ", " + caller
					run(context.Background(), func(ctx context.Context) {
						err := write(ctx, func(txCtx context.Context) error {
							if _, err := rig.pool.Exec(txCtx, `INSERT INTO reuse_probe (v) VALUES ('write')`); err != nil {
								return err
							}
							dctx, release := detach(txCtx)
							defer release()
							dctx, stop := context.WithTimeout(dctx, 5*time.Second)
							defer stop()
							if _, err := rig.pool.Exec(dctx, `INSERT INTO reuse_probe (v) VALUES ('event')`); err != nil {
								return err
							}
							return undo
						})
						require.ErrorIs(t, err, undo, name)
					})
					want++
					assert.Equal(t, want, rig.count(t, "event"), "%s: the event went with the write", name)
					want = rig.count(t, "event")
				}
			}
		}
		assert.Zero(t, rig.count(t, "write"))
		rig.requirePoolFree(t)
	})
}

// A caller that never releases costs its request nothing and the pool no
// connection, even with a transaction or a result left open on a context that
// has no deadline.
func TestDetachOnHeldConn_UnreleasedEndsWithTheRequest(t *testing.T) {
	onEachDialect(t, func(t *testing.T, rig *reuseRig) {
		rig.createProbe(t)
		insert := `INSERT INTO reuse_probe (v) VALUES ('event')`
		for name, leave := range map[string]func(ctx context.Context) error{
			"idle": func(ctx context.Context) error { _, err := rig.pool.Exec(ctx, insert); return err },
			"result": func(ctx context.Context) error {
				_, err := rig.pool.Query(ctx, `SELECT v FROM reuse_probe`)
				return err
			}, //nolint:rowserrcheck,sqlclosecheck // left open on purpose
			"transaction": func(ctx context.Context) error { _, err := rig.pool.Begin(ctx); return err },
		} {
			// More requests than the pool has connections, so a leak shows as
			// a request that gets none.
			for range reusePoolSize + 2 {
				rctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				var dctx context.Context
				rig.serve(rctx, func(ctx context.Context) {
					_, err := rig.session(ctx)
					require.NoError(t, err, name)
					dctx, _ = engine.DetachOnHeldConn(ctx)
					require.NoError(t, leave(dctx), name)
				})
				stop()
				_, err := rig.session(dctx)
				require.Error(t, err, "%s: the context outlived its request", name)
			}
			rig.requirePoolFree(t)
		}
	})
}
