package db

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// idleCheckWait bounds the wait for a connection that is running a statement
// to answer whether it is idle. An idle one answers at once, and a statement
// in progress is an answer in itself.
const idleCheckWait = 100 * time.Millisecond

// BorrowTenantConn lends the caller the tenant connection ctx holds, a
// request's own or one AcquireTenantConn took, when it is scoped to tenant and
// idle. ok is false when ctx holds none, holds one for another tenant, or is
// using it, and the caller then takes a connection of its own.
//
// The connection changes hands rather than being shared, because a *sql.Conn
// serves one user at a time. While it is lent, a query on the request's own
// context takes another from the pool, as the request's first query did. So
// neither side waits for the other, and neither one's statement lands in the
// other's transaction. giveBack returns it to the request, or to the pool when
// the request has taken another. A connection that comes back with something
// still open on it is closed. The loan ends with the request at the latest,
// given back or not, and the returned context reaches no connection after it.
//
// Whether a connection is idle comes from the driver on Postgres and from the
// engine's own account of its connections on MySQL and SQL Server. A pool
// opened any other way than ConnectWithOptions lends none on those two.
func BorrowTenantConn(ctx context.Context, tenant string) (borrowed context.Context, giveBack func(), ok bool) {
	return lend(ctx, tenant, nil)
}

// lend is BorrowTenantConn for work whose context cancel ends, which the end
// of the loan calls. cancel is nil when the work ends another way.
func lend(ctx context.Context, tenant string, cancel context.CancelFunc) (borrowed context.Context, giveBack func(), ok bool) {
	lc := LazyTenantConnFromCtx(ctx)
	if lc == nil || tenant == "" {
		return ctx, nil, false
	}
	loan := &LazyTenantConn{db: lc.db, tenancy: lc.tenancy, tenant: tenant, scoped: true, once: true, cancel: cancel}
	if !lc.takeIdle(tenant, func(conn *sql.Conn) {
		loan.conn = conn
		if lc.loans == nil {
			lc.loans = make(map[*LazyTenantConn]struct{})
		}
		lc.loans[loan] = struct{}{}
	}) {
		return ctx, nil, false
	}
	return WithLazyTenantConn(ctx, loan), sync.OnceFunc(func() { lc.takeBack(loan) }), true
}

// issue marks a statement tenantConn is about to hand the connection to.
// The order of the two is what takeIdle's reading of them relies on.
func (l *LazyTenantConn) issue() {
	l.issuing.Add(1)
	l.handed.Add(1)
}

// sent marks a statement tenantConn handed the connection to as sent. From
// then on idle sees what the statement left open.
func (l *LazyTenantConn) sent() {
	if l != nil {
		l.issuing.Add(-1)
	}
}

// takeIdle takes the connection off l and passes it to take with l locked. It
// reports false when l holds none scoped to tenant or it is in use. The next
// query on l then acquires another.
//
// The connection is asked with l unlocked, because the answer can take
// idleCheckWait. It holds only when no statement was handed the connection
// meanwhile.
func (l *LazyTenantConn) takeIdle(tenant string, take func(*sql.Conn)) bool {
	l.mu.Lock()
	conn, handed := l.conn, l.handed.Load()
	free := conn != nil && l.tenant == tenant && l.issuing.Load() == 0
	l.mu.Unlock()
	if !free || !idleWithin(conn, idleCheckWait) {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != conn || l.issuing.Load() > 0 || l.handed.Load() != handed {
		return false
	}
	l.conn, l.once = nil, false
	take(conn)
	return true
}

// takeBack ends a loan of l's connection, and gives l the connection again
// when it comes back idle.
func (l *LazyTenantConn) takeBack(loan *LazyTenantConn) {
	if loan.cancel != nil {
		loan.cancel()
	}
	loan.mu.Lock()
	tenant := loan.tenant
	loan.mu.Unlock()
	var conn *sql.Conn
	loan.takeIdle(tenant, func(c *sql.Conn) { conn = c })
	busy, nested := loan.end()
	for _, n := range nested {
		n.recall()
	}
	if busy != nil {
		discard(busy)
	}

	l.mu.Lock()
	delete(l.loans, loan)
	if conn != nil && !l.once {
		l.conn, l.tenant, l.once = conn, tenant, true
		conn = nil
	}
	l.mu.Unlock()
	if conn != nil {
		l.putBack(conn, tenant)
	}
}

// recall ends a loan nobody gave back. A query on it answers
// sql.ErrConnDone from here on, and its connection is closed rather than
// pooled, because nothing says what the borrower left on it. That waits for
// what is still open, so it runs aside.
func (l *LazyTenantConn) recall() {
	conn, nested := l.end()
	if l.cancel != nil {
		l.cancel()
	}
	for _, n := range nested {
		n.recall()
	}
	if conn == nil {
		return
	}
	slog.Warn("a lent tenant connection was not given back before the work it belongs to ended, so it is closed", "tenant", l.tenant)
	engine.GoSafe("db-tenant-conn-recall", func() { discard(conn) })
}

// idleWithin reports whether conn proved idle within wait. The check needs the
// lock a running statement holds, so it runs aside: a statement waiting on a
// row the caller locked would otherwise never end.
func idleWithin(conn *sql.Conn, wait time.Duration) bool {
	answer := make(chan bool, 1)
	engine.GoSafe("db-tenant-conn-idle", func() { answer <- idle(conn) })
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case ok := <-answer:
		return ok
	case <-timer.C:
		return false
	}
}

// idle reports whether conn has no transaction open and no result unread. It
// is false for a connection that cannot say.
func idle(conn *sql.Conn) bool {
	free := false
	err := conn.Raw(func(driverConn any) error {
		switch c := driverConn.(type) {
		case *stdlib.Conn:
			pg := c.Conn().PgConn()
			free = pg.TxStatus() == 'I' && !pg.IsBusy() && !pg.IsClosed()
		case interface{ idle() bool }:
			free = c.idle()
		}
		return nil
	})
	return err == nil && free
}
