package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/lyeve-labs/lyeve-core/pkg/engine"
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
	// conn and ctx are set on MySQL, where closing a result that ctx canceled
	// stops its statement on the server.
	conn *mysqlConn
	ctx  context.Context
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
		if r.conn != nil {
			r.conn.stopCanceled(r.ctx)
		}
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
type mysqlConnector struct {
	driver.Connector
	// stopper asks the server to stop what canceled callers left running. Its
	// one connection is outside the pool, because a pool full of slow
	// statements is when there are callers that gave up.
	stopper *sql.DB
}

func newMySQLConnector(c driver.Connector) mysqlConnector {
	stopper := sql.OpenDB(c)
	stopper.SetMaxOpenConns(1)
	stopper.SetConnMaxIdleTime(time.Minute)
	return mysqlConnector{Connector: c, stopper: stopper}
}

// Close is what database/sql calls when the pool closes.
func (c mysqlConnector) Close() error { return c.stopper.Close() }

func (c mysqlConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	mc, ok := conn.(mysqlDriverConn)
	if !ok {
		return conn, nil
	}
	utf8mb4, stop, err := readMySQLSession(ctx, mc)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("read the session: %w", err)
	}
	return &mysqlConn{mysqlDriverConn: mc, prepares: !utf8mb4, stopper: c.stopper, stop: stop}, nil
}

// mysqlSessionQuery asks in one round trip whether the server reads the
// session's statements, and the literals in them, as utf8mb4, and for the
// statement that stops whatever the session runs.
//
// Session ids are counted per server, and one address can lead to several
// servers, so that statement names the server too. On any other it asks for
// session 0, which no server has.
const mysqlSessionQuery = `SELECT @@character_set_client = 'utf8mb4' AND @@character_set_connection = 'utf8mb4',
	CONCAT('KILL QUERY IF(@@hostname = ', QUOTE(@@hostname), ', ', CONNECTION_ID(), ', 0)')`

func readMySQLSession(ctx context.Context, conn driver.QueryerContext) (utf8mb4 bool, stop string, err error) {
	rows, err := conn.QueryContext(ctx, mysqlSessionQuery, nil)
	if err != nil {
		return false, "", err
	}
	defer rows.Close()
	answer := make([]driver.Value, 2)
	if err := rows.Next(answer); err != nil {
		return false, "", err
	}
	text, ok := answer[1].([]byte)
	if !ok {
		return false, "", fmt.Errorf("the statement that stops the session is a %T", answer[1])
	}
	return answer[0] == int64(1), string(text), nil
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
	// stop is the statement that stops what this session runs, sent through
	// stopper.
	stop    string
	stopper *sql.DB
}

// mysqlStopWait bounds the request to stop a statement, the wait for the
// connection it is sent on included.
const mysqlStopWait = 5 * time.Second

// mysqlNoSuchSession is the answer for a session that has ended.
const mysqlNoSuchSession = 1094

// stopCanceled stops on the server the statement that ctx canceled. The driver
// only closes the connection. The server notices that once it has rows to
// send, so until then the statement keeps its CPU and its locks, and a write
// runs to its end and commits.
//
// It is called where a statement failed or its result closed. The driver has
// closed the connection by then if it was the cancel that ended it, so a
// session that can still be used is never named. The caller does not wait.
func (c *mysqlConn) stopCanceled(ctx context.Context) {
	if ctx.Err() == nil || c.IsValid() {
		return
	}
	engine.GoSafe("db-mysql-stop-statement", func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mysqlStopWait)
		defer cancel()
		_, err := c.stopper.ExecContext(ctx, c.stop)
		var myErr *mysql.MySQLError
		if err == nil || (errors.As(err, &myErr) && myErr.Number == mysqlNoSuchSession) {
			return
		}
		slog.WarnContext(ctx, "a canceled statement may still run on the database server", "err", err)
	})
}

// result counts rows as open on c, and stops the statement behind them when
// ctx cancels it.
func (c *mysqlConn) result(ctx context.Context, rows driver.Rows, err error) (driver.Rows, error) {
	if err != nil {
		c.stopCanceled(ctx)
		return rows, err
	}
	rows, err = c.use.result(rows, nil)
	if counted, ok := rows.(*countedRows); ok {
		counted.conn, counted.ctx = c, ctx
	}
	return rows, err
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
	rows, err := c.mysqlDriverConn.QueryContext(ctx, query, bytesAsText(args))
	return c.result(ctx, rows, err)
}

func (c *mysqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.prepares && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	res, err := c.mysqlDriverConn.ExecContext(ctx, query, bytesAsText(args))
	if err != nil {
		c.stopCanceled(ctx)
	}
	return res, err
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
	if err != nil {
		c.stopCanceled(ctx)
	}
	return c.counted(stmt), err
}

func (c *mysqlConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.mysqlDriverConn.Prepare(query)
	return c.counted(stmt), err
}

func (c *mysqlConn) counted(stmt driver.Stmt) driver.Stmt {
	if s, ok := stmt.(mysqlDriverStmt); ok {
		return &mysqlStmt{mysqlDriverStmt: s, conn: c}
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
	conn *mysqlConn
}

func (s *mysqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.mysqlDriverStmt.QueryContext(ctx, args)
	return s.conn.result(ctx, rows, err)
}

func (s *mysqlStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	res, err := s.mysqlDriverStmt.ExecContext(ctx, args)
	if err != nil {
		s.conn.stopCanceled(ctx)
	}
	return res, err
}
