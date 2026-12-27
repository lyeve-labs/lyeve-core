package db

import (
	"context"
	"database/sql/driver"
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

// mysqlConnector opens MySQL connections that keep a connUse.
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
	return &mysqlConn{mysqlDriverConn: mc}, nil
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
	return c.use.result(c.mysqlDriverConn.QueryContext(ctx, query, args))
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
