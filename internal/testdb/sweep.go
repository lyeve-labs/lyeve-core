package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

// Runs that share a server clean up after each other. Each run takes a lock
// named for it before it creates a database, on a connection it keeps until
// its process ends. The server frees the lock with the connection, however
// the process ended, so a database belongs to nobody when its run holds no
// lock and no session is in it.

// lockSQL is how a dialect takes a named lock that lasts as long as its
// session. take answers 1 when it got the lock, and never waits.
type lockSQL struct {
	take string
	// databases lists every database on the server, and 1 beside each one a
	// client has a session in.
	databases string
}

func runLock(run string) string { return "testdb_" + run }

// sweepWait bounds a sweep.
const sweepWait = 2 * time.Minute

// ownNames matches the names this package gives a database, a tenant's from
// Tenant included, with the run in one of the two groups. Any other database
// is left alone.
var ownNames = regexp.MustCompile(`^(?:(?:pgtest|mysqltest|mysqlstock|mssqltest|tenant_[a-z][a-z_]*)_([0-9a-f]{8})_[0-9]+|pgtpl_([0-9a-f]{8}))$`)

func runOf(database string) string {
	m := ownNames.FindStringSubmatch(database)
	if m == nil {
		return ""
	}
	return m[1] + m[2]
}

func (h *harness) takeLock(ctx context.Context, conn *sql.Conn, name string) (bool, error) {
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, h.locks.take, name).Scan(&got); err != nil {
		return false, fmt.Errorf("take lock %s: %w", name, err)
	}
	return got.Int64 == 1, nil
}

// mark is the session that holds a run's lock.
type mark struct {
	h    *harness
	pool *sql.DB

	mu   sync.Mutex
	conn *sql.Conn
	late bool // the server did not give the lock back in time
}

// take opens a session and takes the run's lock on it.
func (m *mark) take(ctx context.Context) error {
	conn, err := m.pool.Conn(ctx)
	if err != nil {
		return err
	}
	got, err := m.h.takeLock(ctx, conn, runLock(m.h.run))
	if err == nil && !got {
		err = fmt.Errorf("another run holds the id %s", m.h.run)
	}
	if err != nil {
		return errors.Join(err, conn.Close())
	}
	m.conn = conn
	return nil
}

// markPing bounds how long the session that holds a run's lock may take to
// answer.
const markPing = 5 * time.Second

// hold makes sure the run still has its lock. A server that recovers from a
// crash ends every session and keeps the databases, and the pools of the
// tests connect again by themselves. The run would go on without its lock,
// and the next one would drop its databases. The server gets the time a
// starting one gets, once: after that each call asks it one time, so a
// server that stays away fails the tests quickly and one that comes back
// serves the rest.
func (m *mark) hold(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ping, cancel := context.WithTimeout(ctx, markPing)
	defer cancel()
	if m.conn.PingContext(ping) == nil {
		return nil
	}
	_ = m.conn.Close() // its session is gone or does not answer
	wait, cancel := context.WithTimeout(ctx, m.h.wait)
	defer cancel()
	err := retry(wait, func() (bool, error) { return m.late, m.take(wait) })
	m.late = err != nil
	if err != nil {
		return fmt.Errorf("the shared %s server ended this run's session: %w", m.h.dialect, err)
	}
	return nil
}

// end gives up the lock. A pool leaves a connection in use open when it
// closes.
func (m *mark) end() error { return errors.Join(m.conn.Close(), m.pool.Close()) }

// retry calls try until it succeeds, until it reports that another call would
// change nothing, or until ctx ends. It returns the last error try gave
// before that.
func retry(ctx context.Context, try func() (final bool, err error)) error {
	var last error
	for {
		final, err := try()
		if err == nil || final {
			return err
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// alive makes sure other runs still see this one as alive, before it creates
// a database on s.
func (s *server) alive(ctx context.Context) error {
	if s.mark == nil {
		return nil
	}
	return s.mark.hold(ctx)
}

// sweep drops the databases of every run that ended. It works on connections
// of its own, so a sweep that is cut short costs this run nothing. Two sweeps
// at once share the work, because one run's lock goes to one of them.
func (h *harness) sweep(ctx context.Context, addr serverAddr) error {
	ctx, cancel := context.WithTimeout(ctx, sweepWait)
	defer cancel()
	admin, err := sql.Open(h.driver, h.adminDSN(addr))
	if err != nil {
		return err
	}
	defer admin.Close()
	admin.SetMaxIdleConns(-1) // a closed connection ends its session and frees its lock

	left, err := h.leftBehind(ctx, admin)
	if err != nil {
		return err
	}
	var failed []error
	for run := range left {
		failed = append(failed, h.sweepRun(ctx, admin, run))
	}
	return errors.Join(failed...)
}

// sweepRun drops one run's databases when the run has ended. It lists them
// again under the run's lock, because the drops before this one took time and
// a run that lost its lock may be back in its databases.
func (h *harness) sweepRun(ctx context.Context, admin *sql.DB, run string) error {
	conn, err := admin.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	free, err := h.takeLock(ctx, conn, runLock(run))
	if err != nil || !free {
		return err
	}
	left, err := h.leftBehind(ctx, conn)
	if err != nil {
		return err
	}
	var failed []error
	for _, name := range left[run] {
		if err := h.drop(ctx, conn, name); err != nil {
			failed = append(failed, fmt.Errorf("drop %s: %w", name, err))
		}
	}
	return errors.Join(failed...)
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// leftBehind lists the databases of every other run, by run. It leaves out a
// run with a session in any of them, which is alive even when it lost its
// lock.
func (h *harness) leftBehind(ctx context.Context, conn queryer) (map[string][]string, error) {
	rows, err := conn.QueryContext(ctx, h.locks.databases)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	defer rows.Close()
	left, inUse := map[string][]string{}, map[string]bool{}
	for rows.Next() {
		var name string
		var used int
		if err := rows.Scan(&name, &used); err != nil {
			return nil, fmt.Errorf("list databases: %w", err)
		}
		if run := runOf(name); run != "" && run != h.run {
			left[run] = append(left[run], name)
			inUse[run] = inUse[run] || used != 0
		}
	}
	for run, used := range inUse {
		if used {
			delete(left, run)
		}
	}
	return left, rows.Err()
}
