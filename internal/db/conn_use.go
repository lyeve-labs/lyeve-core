package db

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"sync/atomic"
)

// connUse is the engine's own account of one connection: how many
// transactions and results are open on it. database/sql says neither, the
// MySQL driver hides an open transaction and the SQL Server driver an unread
// result, so the engine counts them where its connections pass them on.
//
// It sees transactions begun through BeginTx. One opened by a statement's
// text is not counted, and nothing sends such a statement to these pools.
type connUse struct{ open atomic.Int64 }

// result counts rows until they are closed. Rows of a kind it cannot forward
// whole are passed on as they are and stay counted, so their connection is
// never taken for idle.
func (u *connUse) result(rows driver.Rows, err error) (driver.Rows, error) {
	if err != nil || rows == nil {
		return rows, err
	}
	u.open.Add(1)
	if full, ok := rows.(driverRows); ok {
		return &countedRows{driverRows: full, use: u}, nil
	}
	return rows, nil
}

// driverRows is every optional interface that both drivers' rows implement
// and database/sql looks for.
type driverRows interface {
	driver.RowsNextResultSet
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

type countedRows struct {
	driverRows
	use    *connUse
	closed bool
}

// ColumnTypeLength answers for the driver that knows it. For the other,
// false is what database/sql assumes when the method is absent.
func (r *countedRows) ColumnTypeLength(index int) (int64, bool) {
	if l, ok := r.driverRows.(driver.RowsColumnTypeLength); ok {
		return l.ColumnTypeLength(index)
	}
	return 0, false
}

// Close reads what is left of the result, so the connection is free only
// after it.
func (r *countedRows) Close() error {
	err := r.driverRows.Close()
	if !r.closed {
		r.closed = true
		r.use.open.Add(-1)
	}
	return err
}

// mysqlConnector opens MySQL connections that keep a connUse, take bytes as
// text, and prepare a statement with arguments unless the session is utf8mb4.
//
// The driver escapes an argument with a backslash. In GBK, Big5, SJIS and
// others a backslash can be the second byte of a character, so a value could
// end its own quotes and multiStatements would run the rest. In utf8mb3 and
// latin1 the server turns what the charset lacks into a question mark. A DSN,
// a server option and init_connect can each set the charset, so the
// connection asks the server which one it got.
type mysqlConnector struct{ driver.Connector }

func (c mysqlConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	mc, ok := conn.(mysqlDriverConn)
	if !ok {
		return conn, nil
	}
	utf8mb4, err := isUTF8MB4(ctx, mc)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("read the session charset: %w", err)
	}
	return &mysqlConn{mysqlDriverConn: mc, prepares: !utf8mb4}, nil
}

// isUTF8MB4 reports whether the server reads the session's statements, and
// the literals in them, as utf8mb4.
func isUTF8MB4(ctx context.Context, conn driver.QueryerContext) (bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT @@character_set_client = 'utf8mb4' AND @@character_set_connection = 'utf8mb4'", nil)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	answer := make([]driver.Value, 1)
	if err := rows.Next(answer); err != nil {
		return false, err
	}
	return answer[0] == int64(1), nil
}

// mysqlDriverConn is every interface the driver's connection implements and
// database/sql looks for. The driver does not export the type.
type mysqlDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.NamedValueChecker
	driver.Pinger
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

type mysqlConn struct {
	mysqlDriverConn
	use connUse
	// prepares has database/sql prepare each statement with arguments.
	prepares bool
}

func (c *mysqlConn) idle() bool { return c.use.open.Load() == 0 && c.IsValid() }

func (c *mysqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.mysqlDriverConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.use.open.Add(1)
	return &mysqlTx{Tx: tx, use: &c.use}, nil
}

func (c *mysqlConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.prepares && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	return c.use.result(c.mysqlDriverConn.QueryContext(ctx, query, bytesAsText(args)))
}

func (c *mysqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.prepares && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	return c.mysqlDriverConn.ExecContext(ctx, query, bytesAsText(args))
}

// bytesAsText has the driver write a []byte as a plain string, as a prepared
// statement sends it. It marks one as _binary otherwise, and MySQL refuses
// that in a JSON column.
func bytesAsText(args []driver.NamedValue) []driver.NamedValue {
	for i, a := range args {
		if b, ok := a.Value.([]byte); ok {
			args[i].Value = json.RawMessage(b)
		}
	}
	return args
}

func (c *mysqlConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.mysqlDriverConn.PrepareContext(ctx, query)
	return c.counted(stmt), err
}

func (c *mysqlConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.mysqlDriverConn.Prepare(query)
	return c.counted(stmt), err
}

func (c *mysqlConn) counted(stmt driver.Stmt) driver.Stmt {
	if s, ok := stmt.(mysqlDriverStmt); ok {
		return &mysqlStmt{mysqlDriverStmt: s, use: &c.use}
	}
	return stmt
}

// mysqlTx ends after the server has answered the commit or the rollback.
// database/sql calls one of the two, once.
type mysqlTx struct {
	driver.Tx
	use *connUse
}

func (t *mysqlTx) Commit() error {
	defer t.use.open.Add(-1)
	return t.Tx.Commit()
}

func (t *mysqlTx) Rollback() error {
	defer t.use.open.Add(-1)
	return t.Tx.Rollback()
}

type mysqlDriverStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
	driver.NamedValueChecker
}

type mysqlStmt struct {
	mysqlDriverStmt
	use *connUse
}

func (s *mysqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.use.result(s.mysqlDriverStmt.QueryContext(ctx, args))
}
