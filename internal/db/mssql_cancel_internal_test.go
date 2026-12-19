package db

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// database/sql marks a transaction whose context ended as done before its
// rollback takes the connection, and a statement the request sends on the
// same connection in between reaches the driver first. The window is too
// narrow for a test on a server to hold open, so this drives the wrapper
// directly. Every refusal is answered before the driver's connection is
// touched, which is why it can be nil here.
func TestMSSQLCancelConn_RefusesWorkWhileACanceledTransactionIsOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &mssqlCancelConn{}
	tx := &mssqlCancelTx{conn: c, ctx: context.Background(), caller: ctx, release: func() {}}
	c.open.Store(tx)

	require.NoError(t, c.refuse(), "a live transaction refuses nothing")

	cancel()
	_, err := c.PrepareContext(context.Background(), "INSERT INTO t (n) VALUES (1)")
	assert.ErrorIs(t, err, ErrCanceledTxOpen)
	_, err = c.Prepare("INSERT INTO t (n) VALUES (1)")
	assert.ErrorIs(t, err, ErrCanceledTxOpen, "the DML guard runs statements through Prepare")
	_, err = c.BeginTx(context.Background(), driver.TxOptions{})
	assert.ErrorIs(t, err, ErrCanceledTxOpen)

	require.NoError(t, tx.end(nil))
	assert.NoError(t, c.refuse(), "a cancel after the transaction ended refuses nothing")
}

// The guarded pools wrap this connection again and do not pass IsValid on,
// so a discarded connection has to fail its next checkout instead.
func TestMSSQLCancelConn_ResetSessionDropsADiscardedConnection(t *testing.T) {
	c := &mssqlCancelConn{}
	c.discarded.Store(true)
	assert.ErrorIs(t, c.ResetSession(context.Background()), driver.ErrBadConn)
}
