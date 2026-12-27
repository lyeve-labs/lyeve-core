package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// canceledTxGrace bounds how long a commit or rollback on SQL Server waits for
// the server's reply once the transaction's context has ended. A rollback
// takes about as long as the work it undoes, so this is generous.
const canceledTxGrace = 30 * time.Second

// errCanceledTxDiscarded tells database/sql to close the connection rather than
// reuse it.
var errCanceledTxDiscarded = fmt.Errorf("transaction ended without the server's reply: connection discarded: %w", driver.ErrBadConn)

// ErrCanceledTxOpen refuses a statement or a transaction on a SQL Server
// connection whose open transaction has lost its context and not yet rolled
// back. database/sql marks such a transaction done before its rollback takes
// the connection, so a write the caller makes on the same connection in
// between, such as a follow-up on context.WithoutCancel, would run inside the
// transaction and be undone with it while its caller is told it landed. The
// statement is refused rather than held, because the rollback needs the
// connection the statement holds. It wraps core.ErrServiceUnavailable, so the
// caller answers 503 and may retry once the rollback is done. It wraps neither
// driver.ErrBadConn, which would close the connection or retry the statement
// elsewhere, nor a context error, which reads as the client having left. The
// refusal runs when a statement is prepared, so a *sql.Stmt prepared on the
// request's connection before the cancel and run in that window skips it.
// Nothing in the engine prepares a statement on a request's connection today.
var ErrCanceledTxOpen = fmt.Errorf("sql server: a canceled transaction is still rolling back on this connection: %w", core.ErrServiceUnavailable)

// mssqlCancelConnector opens SQL Server connections whose transactions finish
// on the server before the connection is used again.
//
// The driver reads a transaction's commit or rollback reply on the context
// the transaction began with. Once that context has ended it stops waiting
// for the rollback's reply and keeps the connection (go-mssqldb issue 390),
// and database/sql rolls back by itself the moment the context ends. The next
// request written on that connection then fails: the server ends the session
// with "Read: EOF" while it is still rolling back, or answers that it cannot
// resume the transaction. That hits the request that owns the connection and
// whoever takes it from the pool next.
type mssqlCancelConnector struct{ *mssql.Connector }

// Connect dials aside and returns when ctx ends. The driver reads the
// server's prelogin reply under its own dial timeout rather than under ctx,
// so a server that accepts the connection and never answers would hold the
// caller past any bound its context sets. A connection that arrives after the
// caller left is closed.
func (c mssqlCancelConnector) Connect(ctx context.Context) (driver.Conn, error) {
	type dialed struct {
		conn driver.Conn
		err  error
	}
	done := make(chan dialed, 1)
	engine.GoSafe("db-mssql-dial", func() {
		conn, err := c.Connector.Connect(ctx)
		done <- dialed{conn, err}
	})
	var conn driver.Conn
	select {
	case d := <-done:
		if d.err != nil {
			return nil, d.err
		}
		conn = d.conn
	case <-ctx.Done():
		engine.GoSafe("db-mssql-dial-abandoned", func() {
			if d := <-done; d.err == nil {
				_ = d.conn.Close() // err suppressed: nobody waits for this connection
			}
		})
		return nil, ctx.Err()
	}
	mc, ok := conn.(*mssql.Conn)
	if !ok {
		return conn, nil
	}
	return &mssqlCancelConn{Conn: mc}, nil
}

// mssqlCancelConn embeds the driver's connection so every optional interface
// it implements stays visible to database/sql.
type mssqlCancelConn struct {
	*mssql.Conn
	discarded atomic.Bool
	// open is the transaction in progress, whose caller's context decides
	// whether a new statement may run.
	open atomic.Pointer[mssqlCancelTx]
	use  connUse // the results open on it
	// isolated is set once a transaction ran at a level of its own. The
	// server keeps that level on the session after the commit, until the pool
	// resets it.
	isolated atomic.Bool
}

// idle is false for a session at another isolation level as well, so neither
// a request nor a plugin inherits the level the other chose.
func (c *mssqlCancelConn) idle() bool {
	return c.open.Load() == nil && c.use.open.Load() == 0 && !c.isolated.Load() && c.IsValid()
}

// refuse answers ErrCanceledTxOpen while the open transaction's caller
// context has ended. It reads the context itself, because Err is set by the
// time Done closes, which is before database/sql marks the transaction done.
func (c *mssqlCancelConn) refuse() error {
	if t := c.open.Load(); t != nil && t.caller.Err() != nil {
		return ErrCanceledTxOpen
	}
	return nil
}

func (c *mssqlCancelConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.refuse(); err != nil {
		return nil, err
	}
	stmt, err := c.Conn.PrepareContext(ctx, query)
	return c.counted(stmt), err
}

// Prepare is how the DML guard's connection runs a statement.
func (c *mssqlCancelConn) Prepare(query string) (driver.Stmt, error) {
	if err := c.refuse(); err != nil {
		return nil, err
	}
	stmt, err := c.Conn.Prepare(query)
	return c.counted(stmt), err
}

// counted makes stmt's results count as open on c. Every query on SQL Server
// goes through a statement, because the driver's connection runs none itself.
func (c *mssqlCancelConn) counted(stmt driver.Stmt) driver.Stmt {
	if s, ok := stmt.(*mssql.Stmt); ok && s != nil {
		return &mssqlCountedStmt{Stmt: s, use: &c.use}
	}
	return stmt
}

type mssqlCountedStmt struct {
	*mssql.Stmt
	use *connUse
}

func (s *mssqlCountedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.use.result(s.Stmt.QueryContext(ctx, args))
}

func (s *mssqlCountedStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.use.result(s.Stmt.Query(args))
}

// ResetSession drops a discarded connection at the next checkout, for the
// guarded pools, whose connection wrapper does not pass IsValid on.
func (c *mssqlCancelConn) ResetSession(ctx context.Context) error {
	if c.discarded.Load() {
		return driver.ErrBadConn
	}
	c.isolated.Store(false)
	return c.Conn.ResetSession(ctx)
}

// BeginTx hands the driver a context that ends canceledTxGrace after the
// caller's does, so the commit or rollback that follows a cancel still reads
// the server's reply. Each statement keeps the context it is run with, so a
// cancel still stops the statement at once.
func (c *mssqlCancelConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.refuse(); err != nil {
		return nil, err
	}
	// READ COMMITTED is what a session starts at.
	if l := sql.IsolationLevel(opts.Isolation); l != sql.LevelDefault && l != sql.LevelReadCommitted {
		c.isolated.Store(true)
	}
	txCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t := &mssqlCancelTx{conn: c, ctx: txCtx, caller: ctx}
	stop := context.AfterFunc(ctx, func() {
		grace := time.AfterFunc(canceledTxGrace, cancel)
		t.grace.Store(grace)
		// A transaction that ended while this ran has already looked for
		// the timer, so it is stopped here.
		if txCtx.Err() != nil {
			grace.Stop()
		}
	})
	t.release = func() {
		stop()
		cancel()
		if grace := t.grace.Load(); grace != nil {
			grace.Stop()
		}
	}
	tx, err := c.Conn.BeginTx(txCtx, opts)
	if err != nil {
		return nil, t.end(err)
	}
	t.Tx = tx
	c.open.Store(t)
	return t, nil
}

// IsValid is read when the connection goes back to the pool. A connection
// discarded while a *sql.Conn held it can be given back by that Conn's Close
// rather than by the transaction, and is still closed rather than pooled.
func (c *mssqlCancelConn) IsValid() bool {
	return !c.discarded.Load() && c.Conn.IsValid()
}

type mssqlCancelTx struct {
	driver.Tx
	conn    *mssqlCancelConn
	ctx     context.Context
	caller  context.Context
	grace   atomic.Pointer[time.Timer]
	release func()
}

func (t *mssqlCancelTx) Commit() error   { return t.end(t.Tx.Commit()) }
func (t *mssqlCancelTx) Rollback() error { return t.end(t.Tx.Rollback()) }

// end releases the transaction's context. The driver reads a reply that has
// arrived before it looks at the context, so a nil answer means the server
// replied even when the grace ran out meanwhile, and the commit landed. Only
// an error after the grace ran out can mean the driver stopped reading a reply
// the server still owes, and then the connection is discarded.
func (t *mssqlCancelTx) end(err error) error {
	// The transaction is over, so a cancel from here on refuses nothing.
	t.conn.open.CompareAndSwap(t, nil)
	if err == nil || t.ctx.Err() == nil {
		t.release()
		return err
	}
	t.release()
	t.conn.discarded.Store(true)
	return errors.Join(err, errCanceledTxDiscarded)
}
