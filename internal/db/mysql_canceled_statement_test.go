//go:build !mutest

package db_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// longLoops keeps MySQL busy for far longer than a test waits. SLEEP would not
// do: it looks for a closed connection by itself.
const longLoops = "4000000000"

// runningOn lists the sessions of the test's own database that run a
// statement carrying the canceled-probe tag.
func runningOn(t *testing.T, observer *sql.DB) []int64 {
	t.Helper()
	rows, err := observer.QueryContext(context.Background(), `SELECT id FROM information_schema.processlist
		WHERE db = DATABASE() AND id <> CONNECTION_ID() AND info LIKE '%canceled-probe%'`)
	require.NoError(t, err)
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// requireSessionEnds waits until the server has ended the session id. Nothing
// it was sent can run after that.
func requireSessionEnds(t *testing.T, observer *sql.DB, id int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := observer.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM information_schema.processlist WHERE id = ?`, id).Scan(&n)
		return err == nil && n == 0
	}, 3*time.Second, 10*time.Millisecond, "the server still keeps the session of a canceled statement")
}

// killLeftovers ends what a failed test would leave running on the server.
func killLeftovers(t *testing.T, observer *sql.DB) {
	t.Cleanup(func() {
		for _, id := range runningOn(t, observer) {
			_, _ = observer.ExecContext(context.Background(), "KILL ?", id)
		}
	})
}

// MySQL does not notice that a client left until it has rows to send, so a
// canceled statement has to be stopped on the server.
func TestMySQLConn_ACanceledStatementStopsOnTheServer(t *testing.T) {
	pool, dsn := testdb.MySQLWithDSN(t)
	observer := pool.SQLDB()
	_, err := observer.ExecContext(context.Background(), `CREATE TABLE cancel_probe (v INT NOT NULL)`)
	require.NoError(t, err)
	_, err = observer.ExecContext(context.Background(), `INSERT INTO cancel_probe (v) VALUES (1)`)
	require.NoError(t, err)

	guarded, err := db.NewDMLGuardDB(context.Background(), "mysql", dsn)
	require.NoError(t, err)
	defer guarded.Close()

	drain := func(rows *sql.Rows, err error) error {
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
		}
		return rows.Err()
	}
	const busy = `SELECT /* canceled-probe */ BENCHMARK(` + longLoops + `, SHA2('x', 512))`
	for name, run := range map[string]func(ctx context.Context) error{
		"read":         func(ctx context.Context) error { return drain(observer.QueryContext(ctx, busy)) },
		"guarded pool": func(ctx context.Context) error { return drain(guarded.QueryContext(ctx, busy)) },
		// The first row fills the server's send buffer, so the result is open
		// by the time the second one keeps the server busy.
		"open result": func(ctx context.Context) error {
			return drain(observer.QueryContext(ctx, `SELECT /* canceled-probe */ REPEAT('x', 40000), BENCHMARK(IF(n = 1, 1, `+longLoops+`), SHA2('x', 512))
				FROM (SELECT 1 AS n UNION ALL SELECT 2) AS s`))
		},
		"prepared": func(ctx context.Context) error {
			stmt, err := observer.PrepareContext(ctx, `SELECT /* canceled-probe */ BENCHMARK(?, SHA2('x', 512))`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			return drain(stmt.QueryContext(ctx, longLoops))
		},
		"write waiting for a lock": func(ctx context.Context) error {
			_, err := observer.ExecContext(ctx, `UPDATE /* canceled-probe */ cancel_probe SET v = v + 1`)
			return err
		},
		"prepared write": func(ctx context.Context) error {
			stmt, err := observer.PrepareContext(ctx, `UPDATE /* canceled-probe */ cancel_probe SET v = v + ?`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			_, err = stmt.ExecContext(ctx, 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			killLeftovers(t, observer)
			locker, err := observer.BeginTx(context.Background(), nil)
			require.NoError(t, err)
			defer func() { _ = locker.Rollback() }()
			_, err = locker.ExecContext(context.Background(), `UPDATE cancel_probe SET v = v`)
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx) }()
			var running []int64
			require.Eventually(t, func() bool {
				running = runningOn(t, observer)
				return len(running) == 1
			}, 10*time.Second, 10*time.Millisecond, "the statement never started")

			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("the caller still waits for a canceled statement")
			}
			// The lock is given back only then. A prepared write is not listed
			// between its two steps, so an empty list would not prove that it
			// has stopped.
			requireSessionEnds(t, observer, running[0])
		})
	}
	var v int
	require.NoError(t, observer.QueryRowContext(context.Background(), `SELECT v FROM cancel_probe`).Scan(&v))
	assert.Equal(t, 1, v, "a canceled write landed")
}

// A statement whose caller left before it was sent is no reason to end the
// session: an unread result makes the connection busy, not closed, and the
// transaction on it still commits.
func TestMySQLConn_ACancelBeforeTheStatementKeepsTheSession(t *testing.T) {
	pool := testdb.MySQL(t)
	bg := context.Background()
	_, err := pool.SQLDB().ExecContext(bg, `CREATE TABLE cancel_probe (v INT NOT NULL)`)
	require.NoError(t, err)
	conn, err := pool.SQLDB().Conn(bg)
	require.NoError(t, err)
	defer conn.Close()
	tx, err := conn.BeginTx(bg, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(bg, `INSERT INTO cancel_probe (v) VALUES (1), (2)`)
	require.NoError(t, err)
	rows, err := conn.QueryContext(bg, `SELECT v FROM cancel_probe`)
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())

	gone, cancel := context.WithCancel(bg)
	cancel()
	_, err = conn.ExecContext(gone, `UPDATE cancel_probe SET v = 3`)
	require.ErrorIs(t, err, context.Canceled)
	// A session asked to end is gone well within this.
	time.Sleep(300 * time.Millisecond)

	require.NoError(t, rows.Close())
	require.NoError(t, rows.Err())
	require.NoError(t, tx.Commit())
}

// Session ids are counted per server. One address can lead to several
// servers, so the request to stop a statement counts only where it ran.
func TestMySQLConn_AnotherServerStopsNothing(t *testing.T) {
	pool := testdb.MySQL(t)
	observer := pool.SQLDB()
	killLeftovers(t, observer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := observer.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var host string
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT @@hostname`).Scan(&host))
	stop := db.MySQLStopStatement(conn)
	require.Contains(t, stop, host)

	done := make(chan error, 1)
	go func() {
		var n int
		done <- conn.QueryRowContext(ctx, `SELECT /* canceled-probe */ BENCHMARK(`+longLoops+`, SHA2('x', 512))`).Scan(&n)
	}()
	require.Eventually(t, func() bool { return len(runningOn(t, observer)) == 1 }, 10*time.Second, 10*time.Millisecond)

	_, err = observer.ExecContext(context.Background(), strings.Replace(stop, host, "another-server", 1))
	require.Error(t, err)
	select {
	case err := <-done:
		t.Fatalf("another server's request ended the statement: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_, err = observer.ExecContext(context.Background(), stop)
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the server that runs the statement did not stop it")
	}
}

// The session that stops statements ends with the pool it serves.
func TestMySQLConn_ClosingThePoolLeavesNoSession(t *testing.T) {
	pool, dsn := testdb.MySQLWithDSN(t)
	observer := pool.SQLDB()
	killLeftovers(t, observer)
	const tag = "canceled_probe_pool"
	named := dsn + "&connectionAttributes=program_name:" + tag
	sessions := func() int {
		var n int
		require.NoError(t, observer.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM performance_schema.session_connect_attrs
			WHERE attr_name = 'program_name' AND attr_value = ?`, tag).Scan(&n))
		return n
	}
	engine, err := db.Connect(context.Background(), named, 2)
	require.NoError(t, err)
	guarded, err := db.NewLockDB(context.Background(), "mysql", named)
	require.NoError(t, err)
	for _, p := range []*sql.DB{engine.SQLDB(), guarded} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		var n int
		require.Error(t, p.QueryRowContext(ctx, `SELECT /* canceled-probe */ BENCHMARK(`+longLoops+`, SHA2('x', 512))`).Scan(&n))
		cancel()
		require.Eventually(t, func() bool { return len(runningOn(t, observer)) == 0 }, 3*time.Second, 10*time.Millisecond)
	}
	require.Positive(t, sessions())
	engine.Close()
	require.NoError(t, guarded.Close())
	assert.Eventually(t, func() bool { return sessions() == 0 }, 3*time.Second, 10*time.Millisecond)
}

// A pool closed right after a cancel still stops the statement. A write that
// waits for a lock would land once it got the lock otherwise.
func TestMySQLConn_ClosingThePoolWaitsForItsStops(t *testing.T) {
	pool, dsn := testdb.MySQLWithDSN(t)
	observer := pool.SQLDB()
	killLeftovers(t, observer)
	bg := context.Background()
	_, err := observer.ExecContext(bg, `CREATE TABLE cancel_probe (v INT NOT NULL)`)
	require.NoError(t, err)
	_, err = observer.ExecContext(bg, `INSERT INTO cancel_probe (v) VALUES (1)`)
	require.NoError(t, err)
	for range 5 {
		engine, err := db.Connect(bg, dsn, 2)
		require.NoError(t, err)
		locker, err := observer.BeginTx(bg, nil)
		require.NoError(t, err)
		_, err = locker.ExecContext(bg, `UPDATE cancel_probe SET v = v`)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
		_, err = engine.SQLDB().ExecContext(ctx, `UPDATE /* canceled-probe */ cancel_probe SET v = v + 1`)
		cancel()
		engine.Close()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, locker.Rollback())
		require.Eventually(t, func() bool { return len(runningOn(t, observer)) == 0 }, 3*time.Second, 10*time.Millisecond)
	}
	var v int
	require.NoError(t, observer.QueryRowContext(bg, `SELECT v FROM cancel_probe`).Scan(&v))
	assert.Equal(t, 1, v, "a write that had failed landed after its pool closed")
}
