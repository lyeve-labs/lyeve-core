package db

import (
	"context"
	"database/sql"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// stalledServer accepts connections and never answers, the way a database
// that has stopped responding holds a client's dial.
func stalledServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

// openStalledPool opens a pool the way Connect does, minus the ping that
// would fail against a server that never answers.
func openStalledPool(t *testing.T, engine, dsn string) *sqlDB {
	t.Helper()
	d, err := dialect.New(engine)
	require.NoError(t, err)
	var raw *sql.DB
	if engine == "mssql" {
		connector, err := mssqlConnector(dsn, time.Second)
		require.NoError(t, err)
		raw = sql.OpenDB(mssqlCancelConnector{connector})
	} else {
		raw, err = sql.Open(driverNameFor(engine), driverDSN(engine, dsn))
		require.NoError(t, err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return &sqlDB{db: raw, dialect: d}
}

// A pool with room dials a new connection under the acquire's context, and a
// server that never answers holds that dial. Each driver reports the canceled
// dial in its own words, and each has to come back as the busy refusal within
// the bound.
func TestAcquire_StalledServerRefusesWithinTheBound(t *testing.T) {
	addr := stalledServer(t)
	dsns := map[string]string{
		"postgres": "postgres://u:p@" + addr + "/d?sslmode=disable",
		"mysql":    "mysql://u:p@tcp(" + addr + ")/d",
		"mssql":    "sqlserver://u:p@" + addr + "?database=d&encrypt=disable",
	}
	const bound = 300 * time.Millisecond
	for name, dsn := range dsns {
		t.Run(name, func(t *testing.T) {
			pool := openStalledPool(t, name, dsn)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx, scope := engine.WithAcquireScope(ctx, bound)

			start := time.Now()
			_, err := pool.QueryRow(ctx, "SELECT 1")
			elapsed := time.Since(start)

			require.ErrorIs(t, err, core.ErrDatabaseBusy)
			assert.ErrorIs(t, err, core.ErrServiceUnavailable)
			assert.True(t, scope.Refused())
			assert.GreaterOrEqual(t, elapsed, bound)
			assert.Less(t, elapsed, bound+time.Second)
		})
	}
}

// A dial on a pool with room is not a wait in the queue. While the shedder
// shortens a request's bound, a slow dial still gets the request's own
// bound, and its time stays out of the shedder's signal.
func TestAcquire_ShedBoundSparesADial(t *testing.T) {
	addr := stalledServer(t)
	pool := openStalledPool(t, "postgres", "postgres://u:p@"+addr+"/d?sslmode=disable")
	const limit = 300 * time.Millisecond
	ctx, scope := engine.WithAcquireScope(context.Background(), limit)
	scope.Shed(20 * time.Millisecond)
	TakeAcquireWaits()

	start := time.Now()
	_, err := pool.QueryRow(ctx, "SELECT 1")
	elapsed := time.Since(start)

	require.ErrorIs(t, err, core.ErrDatabaseBusy)
	assert.GreaterOrEqual(t, elapsed, limit)
	w := TakeAcquireWaits()
	assert.Zero(t, w.Ended, "a dial is not a queued wait")
	assert.Zero(t, w.Waiting)
}
