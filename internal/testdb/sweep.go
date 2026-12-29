package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Runs that share a server clean up after each other. Each run takes a lock
// named for it before it creates a database, on a connection it keeps until
// its process ends. The server frees the lock with the connection, however
// the process ended, so a database whose run holds no lock belongs to nobody.

// lockSQL is how a dialect takes a named lock that lasts as long as its
// session. take answers 1 when it got the lock, and never waits.
type lockSQL struct {
	take      string
	databases string // lists every database on the server
}

// sweepLock is held by the one run that is dropping databases.
const sweepLock = "testdb_sweep"

func runLock(run string) string { return "testdb_" + run }

// sweepWait bounds a sweep, the wait for another run's included.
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

func (h *harness) markAlive(ctx context.Context, conn *sql.Conn) error {
	got, err := h.takeLock(ctx, conn, runLock(h.run))
	if err == nil && !got {
		err = fmt.Errorf("another run holds the id %s", h.run)
	}
	return err
}

// sweep drops the databases of every run whose lock is free. It works on a
// connection of its own, whose end frees every lock it took, so a sweep that
// is cut short costs neither this run its mark nor the next one its turn.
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

	for {
		got, err := h.takeLock(ctx, conn, sweepLock)
		if err != nil {
			return err
		}
		if got {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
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

// leftBehind lists the databases of every other run, by run.
func (h *harness) leftBehind(ctx context.Context, conn *sql.Conn) (map[string][]string, error) {
	rows, err := conn.QueryContext(ctx, h.locks.databases)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	defer rows.Close()
	left := map[string][]string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("list databases: %w", err)
		}
		if run := runOf(name); run != "" && run != h.run {
			left[run] = append(left[run], name)
		}
	}
	return left, rows.Err()
}
