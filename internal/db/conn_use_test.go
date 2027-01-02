package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quietConn is a MySQL connection that always calls itself valid. The driver
// calls one invalid while bytes of a result wait in its buffer, which hides a
// result nobody counted until the buffer runs dry in the middle of a longer
// one.
type quietConn struct {
	mysqlDriverConn
	skipText bool
}

func (c quietConn) Close() error                                 { return nil }
func (c quietConn) IsValid() bool                                { return true }
func (c quietConn) ResetSession(context.Context) error           { return nil }
func (c quietConn) CheckNamedValue(*driver.NamedValue) error     { return nil }
func (c quietConn) Prepare(string) (driver.Stmt, error)          { return quietStmt{}, nil }
func (c quietConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c quietConn) Driver() driver.Driver                        { return nil }

func (c quietConn) PrepareContext(context.Context, string) (driver.Stmt, error) {
	return quietStmt{}, nil
}

func (c quietConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.skipText && !strings.Contains(query, "@@character_set") {
		return nil, driver.ErrSkip
	}
	return &oneRow{}, nil
}

type quietStmt struct{ mysqlDriverStmt }

func (quietStmt) Close() error                             { return nil }
func (quietStmt) NumInput() int                            { return -1 }
func (quietStmt) CheckNamedValue(*driver.NamedValue) error { return nil }
func (quietStmt) QueryContext(context.Context, []driver.NamedValue) (driver.Rows, error) {
	return &oneRow{}, nil
}

type oneRow struct {
	driverRows
	read bool
}

func (r *oneRow) Columns() []string      { return []string{"v"} }
func (r *oneRow) Close() error           { return nil }
func (r *oneRow) HasNextResultSet() bool { return false }
func (r *oneRow) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	dest[0] = int64(1)
	if len(dest) > 1 {
		dest[1] = []byte("KILL CONNECTION 0")
	}
	return nil
}

func TestMySQLConn_CountsAResultUntilItIsClosed(t *testing.T) {
	for name, skipText := range map[string]bool{"text": false, "prepared": true} {
		t.Run(name, func(t *testing.T) {
			pool := sql.OpenDB(newMySQLConnector(quietConn{skipText: skipText}))
			defer pool.Close()
			ctx := context.Background()
			conn, err := pool.Conn(ctx)
			require.NoError(t, err)
			defer conn.Close()
			assert.True(t, idle(conn))

			rows, err := conn.QueryContext(ctx, "q")
			require.NoError(t, err)
			require.True(t, rows.Next())
			assert.False(t, idle(conn), "rows still open")
			require.False(t, rows.Next())
			require.NoError(t, rows.Err())
			assert.True(t, idle(conn), "rows read to their end")
			require.NoError(t, rows.Close())

			row := conn.QueryRowContext(ctx, "q")
			assert.False(t, idle(conn), "a row not scanned")
			var v int
			require.NoError(t, row.Scan(&v))
			assert.True(t, idle(conn), "the row was scanned")
		})
	}
}
