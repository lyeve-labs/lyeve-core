package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

// canceledTxGrace bounds how long a commit or rollback on SQL Server waits for
// the server's reply once the transaction's context has ended. A rollback
// takes about as long as the work it undoes, so this is generous.
const canceledTxGrace = 30 * time.Second

// errCanceledTxDiscarded tells database/sql to close the connection rather than
// reuse it.
var errCanceledTxDiscarded = fmt.Errorf("transaction ended without the server's reply: connection discarded: %w", driver.ErrBadConn)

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

func (c mssqlCancelConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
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
}

// BeginTx hands the driver a context that ends canceledTxGrace after the
// caller's does, so the commit or rollback that follows a cancel still reads
// the server's reply. Each statement keeps the context it is run with, so a
// cancel still stops the statement at once.
func (c *mssqlCancelConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	txCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t := &mssqlCancelTx{conn: c, ctx: txCtx}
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
	if err == nil || t.ctx.Err() == nil {
		t.release()
		return err
	}
	t.release()
	t.conn.discarded.Store(true)
	return errors.Join(err, errCanceledTxDiscarded)
}
