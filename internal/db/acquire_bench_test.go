package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"testing"

	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// A driver that answers every statement at once, so a benchmark on it
// measures the pool and acquire path alone, with no database round trip.

func init() { sql.Register("acquirebench", benchDriver{}) }

type benchDriver struct{}

func (benchDriver) Open(string) (driver.Conn, error) { return benchConn{}, nil }

type benchConn struct{}

func (benchConn) Prepare(string) (driver.Stmt, error) { return benchStmt{}, nil }
func (benchConn) Close() error                        { return nil }
func (benchConn) Begin() (driver.Tx, error)           { return benchTx{}, nil }

type benchTx struct{}

func (benchTx) Commit() error   { return nil }
func (benchTx) Rollback() error { return nil }

type benchStmt struct{}

func (benchStmt) Close() error                               { return nil }
func (benchStmt) NumInput() int                              { return -1 }
func (benchStmt) Exec([]driver.Value) (driver.Result, error) { return driver.RowsAffected(1), nil }
func (benchStmt) Query([]driver.Value) (driver.Rows, error)  { return &benchRows{}, nil }

type benchRows struct{ done bool }

func (*benchRows) Columns() []string { return []string{"n"} }
func (*benchRows) Close() error      { return nil }
func (r *benchRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

func benchPool(b *testing.B) *sql.DB {
	b.Helper()
	pool, err := sql.Open("acquirebench", "")
	if err != nil {
		b.Fatal(err)
	}
	pool.SetMaxOpenConns(25)
	pool.SetMaxIdleConns(25)
	b.Cleanup(func() { _ = pool.Close() })
	return pool
}

// BenchmarkAcquire compares a read straight on the pool, the path before the
// bound, with the bounded path, outside a request and inside one.
func BenchmarkAcquire(b *testing.B) {
	scoped, _ := engine.WithAcquireScope(context.Background(), AcquireWaitLimit)
	contexts := []struct {
		name string
		ctx  context.Context
	}{
		{"no-scope", context.Background()},
		{"request", scoped},
	}
	b.Run("QueryRow/pool", func(b *testing.B) {
		pool := benchPool(b)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			var n int
			for pb.Next() {
				if err := pool.QueryRowContext(context.Background(), "q").Scan(&n); err != nil {
					b.Error(err)
				}
			}
		})
	})
	for _, c := range contexts {
		b.Run("QueryRow/bounded-"+c.name, func(b *testing.B) {
			pool := benchPool(b)
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				var n int
				for pb.Next() {
					row, err := queryRowOnPool(c.ctx, pool, "q", nil)
					if err == nil {
						err = row.Scan(&n)
					}
					if err != nil {
						b.Error(err)
					}
				}
			})
		})
	}
	b.Run("Exec/pool", func(b *testing.B) {
		pool := benchPool(b)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := pool.ExecContext(context.Background(), "q"); err != nil {
					b.Error(err)
				}
			}
		})
	})
	for _, c := range contexts {
		b.Run("Exec/bounded-"+c.name, func(b *testing.B) {
			pool := benchPool(b)
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					_, err := onPoolConn(c.ctx, pool, false, func(conn runner) (sql.Result, error) {
						return conn.ExecContext(c.ctx, "q")
					})
					if err != nil {
						b.Error(err)
					}
				}
			})
		})
	}
}
