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

// ownNames matches the names this package gives a database, with the run in
// one of the two groups. Any other database is left alone.
var ownNames = regexp.MustCompile(`^(?:(?:pgtest|mysqltest|mysqlstock|mssqltest)_([0-9a-f]{8})_[0-9]+|pgtpl_([0-9a-f]{8}))$`)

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
	lost error // why the lock could not be taken again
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

// markWait bounds how long a run that lost its lock tries to take it again.
const markWait = 15 * time.Second

// hold makes sure the run still has its lock. A server that recovers from a
// crash ends every session and keeps the databases, and the pools of the
// tests connect again by themselves. The run would go on without its lock,
// and the next one would drop its databases.
func (m *mark) hold(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lost != nil {
		return m.lost
	}
	ctx, cancel := context.WithTimeout(ctx, markWait)
	defer cancel()
	if m.conn.PingContext(ctx) == nil {
		return nil
	}
	_ = m.conn.Close() // the session is gone already
	err := retry(ctx, func() (bool, error) { return false, m.take(ctx) })
	if err != nil {
		m.lost = fmt.Errorf("the shared %s server ended this run's session: %w", m.h.dialect, err)
	}
	return m.lost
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

// sweep drops the databases of every run that ended. It works on a
// connection of its own, whose end frees every lock it took, so a sweep that
// is cut short costs this run nothing. Two sweeps at once share the work,
// because one run's lock goes to one of them.
func (h *harness) sweep(ctx context.Context, addr serverAddr) error {
	ctx, cancel := context.WithTimeout(ctx, sweepWait)
	defer cancel()
	admin, err := sql.Open(h.driver, h.adminDSN(addr))
	if err != nil {
		return err
	}
	defer admin.Close()
	conn, err := admin.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	left, err := h.leftBehind(ctx, conn)
	if err != nil {
		return err
	}
	var failed []error
	for run, names := range left {
		dead, err := h.takeLock(ctx, conn, runLock(run))
		if err != nil {
			return errors.Join(append(failed, err)...)
		}
		if !dead {
			continue
		}
		for _, name := range names {
			if err := h.drop(ctx, conn, name); err != nil {
				failed = append(failed, fmt.Errorf("drop %s: %w", name, err))
			}
		}
	}
	return errors.Join(failed...)
}

// leftBehind lists the databases of every other run, by run. It leaves out a
// run with a session in any of them, which is alive even when it lost its
// lock.
func (h *harness) leftBehind(ctx context.Context, conn *sql.Conn) (map[string][]string, error) {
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
