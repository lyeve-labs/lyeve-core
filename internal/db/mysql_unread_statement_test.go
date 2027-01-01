//go:build !mutest

package db_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// slowNetwork passes connections on to a MySQL server. It holds back the
// bytes of a statement that carries the canceled-probe tag, as a busy host or
// a slow network does, and says so on held. They go on to the server once
// release closes.
type slowNetwork struct {
	addr    string
	held    chan struct{}
	release chan struct{}
}

func newSlowNetwork(t *testing.T, server string) *slowNetwork {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	n := &slowNetwork{addr: ln.Addr().String(), held: make(chan struct{}, 1), release: make(chan struct{})}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go n.pass(client, server)
		}
	}()
	return n
}

func (n *slowNetwork) pass(client net.Conn, server string) {
	defer client.Close()
	up, err := net.Dial("tcp", server)
	if err != nil {
		return
	}
	defer up.Close()
	go func() { _, _ = io.Copy(client, up) }()
	buf := make([]byte, 64<<10)
	for {
		read, err := client.Read(buf)
		if bytes.Contains(buf[:read], []byte("canceled-probe")) {
			n.held <- struct{}{}
			<-n.release
		}
		if _, werr := up.Write(buf[:read]); err != nil || werr != nil {
			return
		}
	}
}

// A statement can still be on its way when its caller gives up. The server
// has nothing to stop then, and would run the statement once it arrived.
func TestMySQLConn_AStatementThatArrivesAfterItsCancelDoesNotRun(t *testing.T) {
	pool, dsn := testdb.MySQLWithDSN(t)
	observer := pool.SQLDB()
	bg := context.Background()
	_, err := observer.ExecContext(bg, `CREATE TABLE cancel_probe (v INT NOT NULL)`)
	require.NoError(t, err)
	_, err = observer.ExecContext(bg, `INSERT INTO cancel_probe (v) VALUES (1)`)
	require.NoError(t, err)

	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	network := newSlowNetwork(t, cfg.Addr)
	engine, err := db.Connect(bg, strings.Replace(dsn, cfg.Addr, network.addr, 1), 2)
	require.NoError(t, err)
	conn, err := engine.SQLDB().Conn(bg)
	require.NoError(t, err)
	var session int64
	require.NoError(t, conn.QueryRowContext(bg, `SELECT CONNECTION_ID()`).Scan(&session))

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := conn.ExecContext(ctx, `UPDATE /* canceled-probe */ cancel_probe SET v = v + 1`)
		done <- err
	}()
	<-network.held
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	_ = conn.Close()
	engine.Close() // returns once the server has answered the stop
	close(network.release)

	requireSessionEnds(t, observer, session)
	var v int
	require.NoError(t, observer.QueryRowContext(bg, `SELECT v FROM cancel_probe`).Scan(&v))
	assert.Equal(t, 1, v, "a write landed that arrived after its caller was told it was canceled")
}
