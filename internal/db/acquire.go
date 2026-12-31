package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// AcquireWaitLimit is the longest a request waits for a pooled connection.
// Past it the pool refuses with core.ErrDatabaseBusy. A request queued that
// long is better answered by a refusal the client can retry than by a
// response that arrives after the client gave up, and a queue with no bound
// holds a goroutine and its memory for every request past capacity.
//
// The bound covers the wait alone, and only a request's wait: it applies
// through the engine.AcquireScope the request carries. A query that got its
// connection runs under its own context for as long as that allows, and work
// with no scope waits as long as its context allows.
const AcquireWaitLimit = 5 * time.Second

// badConnRetries is how many more connections a statement is tried on when
// the driver reports, before sending anything, that the one it got is dead.
// database/sql retries the same way for a statement it runs on the pool.
const badConnRetries = 2

// refusalLogEvery spaces the warnings a refusal logs, so a pool refusing
// thousands of requests a second writes one line per interval with the count.
const refusalLogEvery = 10 * time.Second

var errAcquireBound = errors.New("pool acquire bound reached")

// AcquireWaits is what requests' acquires did since the last read.
type AcquireWaits struct {
	// Shortest is the shortest wait of a request's acquire that ended in the
	// window, or zero when none ended.
	Shortest time.Duration
	// Ended counts the requests' acquires that ended in the window, refusals
	// included.
	Ended int64
	// Waiting counts the requests' acquires still waiting when the window
	// was read.
	Waiting int64
}

var (
	waitShortest     atomic.Int64 // nanoseconds, math.MaxInt64 when no acquire ended
	waitEnded        atomic.Int64
	waitWaiting      atomic.Int64
	refusals         atomic.Int64
	refusalsSinceLog atomic.Int64
	refusalLoggedAt  atomic.Int64 // unix nanoseconds of the last warning
)

func init() { waitShortest.Store(math.MaxInt64) }

// TakeAcquireWaits reads the requests' acquires that ended since the last
// call and starts a new window. The load shedder reads it on its poll
// interval. The shortest wait in a window is how long a request waits even at
// the queue's shortest, so it reads high only while a queue stands, and a
// pool that is full but moving reads near zero. Acquires outside a request,
// such as a scheduled job's, are not counted.
func TakeAcquireWaits() AcquireWaits {
	shortest := waitShortest.Swap(math.MaxInt64)
	w := AcquireWaits{Ended: waitEnded.Swap(0), Waiting: waitWaiting.Load()}
	if shortest != math.MaxInt64 {
		w.Shortest = time.Duration(shortest)
	}
	return w
}

// AcquireRefusals is how many requests the pool refused since start, each
// counted once however many of its reads were refused.
func AcquireRefusals() int64 { return refusals.Load() }

func recordWait(d time.Duration) {
	waitEnded.Add(1)
	for {
		cur := waitShortest.Load()
		if int64(d) >= cur || waitShortest.CompareAndSwap(cur, int64(d)) {
			return
		}
	}
}

// requestScope returns the acquire scope of the request ctx belongs to, or
// nil when ctx is outside a request or its handler has returned.
func requestScope(ctx context.Context) *engine.AcquireScope {
	scope := engine.AcquireScopeFrom(ctx)
	if scope == nil || scope.Ended() {
		return nil
	}
	return scope
}

// acquireConn takes a connection from pool on the terms of AwaitPool.
func acquireConn(ctx context.Context, pool *sql.DB) (*sql.Conn, error) {
	return AwaitPool(ctx, pool, pool.Conn)
}

// AwaitPool runs wait, which waits for a connection of pool, on the terms of
// the request ctx belongs to. Inside a request it waits at most the bound of
// the request's scope, and outside one as long as ctx allows. The bound
// applies to the wait alone: what wait returns carries no deadline.
//
// Reads that requests share go through here too. Each request then waits for
// the shared read as it would for a connection of its own, so it is refused
// at its own bound and the shedder sees every request that queues.
//
// The refusal is read from the bound's own cause rather than from the error,
// because a pool with room dials a new connection under the same context, and
// the MySQL and SQL Server drivers answer a canceled dial with errors of their
// own.
//
// Only an acquire that found every connection in use is a wait in the queue.
// One that found room takes an idle connection or dials a new one, and the
// dial's time says how slow the database answers a new session, not that
// requests queue. So only the first kind feeds the shedder's signal, and the
// shedder's short bound applies to it alone: a dial keeps the request's own
// bound. Pending dials count as in use, so a database that stalls every dial
// fills the pool and the acquires behind them are queued ones.
func AwaitPool[T any](ctx context.Context, pool interface{ Stats() sql.DBStats }, wait func(context.Context) (T, error)) (T, error) {
	scope := requestScope(ctx)
	if scope == nil {
		return wait(ctx)
	}
	var none T
	if scope.Refused() {
		return none, fmt.Errorf("%w: refused earlier in this request", core.ErrDatabaseBusy)
	}
	st := pool.Stats()
	queued := st.MaxOpenConnections > 0 && st.InUse >= st.MaxOpenConnections
	bound := scope.Limit()
	if queued {
		bound = scope.Bound()
		waitWaiting.Add(1)
	}
	// The clock starts before the deadline is set, so a wait the bound ended
	// never measures shorter than the bound.
	start := time.Now()
	actx, cancel := context.WithTimeoutCause(ctx, bound, errAcquireBound)
	defer cancel()
	got, err := wait(actx)
	if queued {
		waitWaiting.Add(-1)
		recordWait(time.Since(start))
	}
	if err == nil {
		return got, nil
	}
	if ctx.Err() == nil && errors.Is(context.Cause(actx), errAcquireBound) {
		if scope.MarkRefused() {
			countRefusal(bound)
		}
		return none, fmt.Errorf("%w: no connection within %s", core.ErrDatabaseBusy, bound)
	}
	return none, err
}

// countRefusal counts a refused request and warns at most once per
// refusalLogEvery, naming the bound that applied to the latest one.
func countRefusal(bound time.Duration) {
	refusals.Add(1)
	refusalsSinceLog.Add(1)
	now := time.Now().UnixNano()
	last := refusalLoggedAt.Load()
	if now-last >= int64(refusalLogEvery) && refusalLoggedAt.CompareAndSwap(last, now) {
		slog.Warn("database pool refused requests: no connection came free within the wait bound",
			"refused", refusalsSinceLog.Swap(0),
			"bound", bound.String(),
		)
	}
}

// runner is what a statement runs on: the pool itself, or one connection
// taken from it.
type runner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
	PingContext(ctx context.Context) error
}

// onPoolConn runs fn on pool, inside a request on a connection acquireConn
// took from it under the request's bound.
//
// Outside a request fn runs on the pool itself, which acquires, retries a
// dead connection and releases as database/sql always has, at no cost over
// it. Inside one, held says whether fn's result goes on using the
// connection, as rows, a row or a transaction do. Such a connection returns
// to the pool once that result is closed, and any other returns when fn
// does. A statement the driver refused on a dead connection before sending
// it runs again on another, as database/sql does.
func onPoolConn[T any](ctx context.Context, pool *sql.DB, held bool, fn func(runner) (T, error)) (T, error) {
	if requestScope(ctx) == nil {
		return fn(pool)
	}
	for attempt := 0; ; attempt++ {
		conn, err := acquireConn(ctx, pool)
		if err != nil {
			var zero T
			return zero, err
		}
		v, err := fn(conn)
		if errors.Is(err, driver.ErrBadConn) && attempt < badConnRetries {
			_ = conn.Close() // database/sql already discarded the dead connection
			continue
		}
		if err != nil || !held {
			_ = conn.Close() // err suppressed: Close only returns the connection to the pool
			return v, err
		}
		// Close blocks until the rows or the transaction release the
		// connection, and then hands it back to the pool.
		engine.GoSafe("db-release-held-conn", func() { _ = conn.Close() })
		return v, nil
	}
}
