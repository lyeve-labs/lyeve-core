package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	mssql "github.com/microsoft/go-mssqldb"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/sqlx"
)

// writeLockWait bounds how long a write waits behind another holding the same
// lock. A ceiling write holds it for a count and an insert, so after a wait this
// long the holder is stuck, or itself waits for a second lock, and the caller is
// answered with an outage rather than queued behind it.
const writeLockWait = 10 * time.Second

// writeLockRelease bounds the MySQL release, which runs on its own context so a
// canceled request still gives the lock back.
const writeLockRelease = 5 * time.Second

// ErrWriteLockTimeout is returned when the lock was not granted within
// writeLockWait. It wraps core.ErrServiceUnavailable, so httpx.StatusFor and
// httpx.StoreStatusFor both answer 503, and the caller may retry.
var ErrWriteLockTimeout = fmt.Errorf("write lock: not granted in time: %w", core.ErrServiceUnavailable)

// ErrNestedWriteLock is returned when a serialized write asks for a transaction
// of its own. The write already holds a transaction on the context, and none of
// the three engines nests one inside another.
var ErrNestedWriteLock = errors.New("write lock: a serialized write cannot open another transaction")

type writeTxKey struct{}

// openWrite is the transaction a serialized write runs in.
type openWrite struct {
	tx     *sql.Tx
	engine string
	dbName string

	mu sync.Mutex
	// session names the locks MySQL's session holds, which the transaction's
	// end does not give back.
	session []string
	// lost is the first failure that ended the write: a deadlock over rows, or
	// any error an inner write came back with that a transaction is retried for.
	// Only the whole write can start over, so nothing more runs in it.
	lost error
}

// ran takes the outcome of a statement or a joined write in the write, and
// returns it. A deadlock over rows ends the write, because MySQL and SQL Server
// have rolled the transaction back, and MySQL would commit a later statement on
// its own. A savepoint recovers one on Postgres, which refuses later statements
// itself.
//
// MySQL and SQL Server can report the deadlock of a locking read while its rows
// are read. The caller alone sees that, so it is recorded only when an inner or
// joined write returns it. SQL Server's driver refuses what comes after it, and
// MySQL does not.
func (w *openWrite) ran(err error) error {
	var my *mysql.MySQLError
	var ms mssql.Error
	if errors.As(err, &my) && my.Number == 1213 || errors.As(err, &ms) && ms.Number == 1205 {
		w.lose(err)
	}
	return err
}

// innerEnded takes the outcome of an inner write, and returns it.
func (w *openWrite) innerEnded(err error) error {
	if sqlx.IsRetryableTxError(err) {
		w.lose(err)
	}
	return err
}

func (w *openWrite) lose(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lost == nil {
		w.lost = err
	}
}

// lostTo returns the failure that ended the write, or nil.
func (w *openWrite) lostTo() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lost
}

// currentWrite returns the serialized write running on ctx, or nil.
func currentWrite(ctx context.Context) *openWrite {
	w, _ := ctx.Value(writeTxKey{}).(*openWrite)
	return w
}

// writeTx returns the transaction a serialized write holds on ctx, or nil.
func writeTx(ctx context.Context) *sql.Tx {
	if w := currentWrite(ctx); w != nil {
		return w.tx
	}
	return nil
}

// withoutWriteTx takes the transaction of a serialized write off ctx, so a
// query made with the result commits on its own.
func withoutWriteTx(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeTxKey{}, (*openWrite)(nil))
}

// afterCommit runs fn once the transaction a serialized write holds on ctx
// commits, and not at all when it rolls back. Outside one it runs fn now.
// fn gets the context the write was started with, which carries no
// transaction, so it may query the pool.
func afterCommit(ctx context.Context, fn func(context.Context)) {
	if writeTx(ctx) == nil {
		fn(ctx)
		return
	}
	core.AfterCommit(ctx, fn)
}

// SerializeWrite runs fn inside a transaction that holds an exclusive lock
// named key, so two callers with the same key run one after the other on every
// replica of the install. It is how a ceiling holds: the count and the insert
// both run in fn, and the next caller counts only after the first committed.
//
// Every query fn makes through this pool with the context it is handed runs in
// that transaction, on one connection, so fn needs no querier of its own and a
// pool of N connections serves N waiting writers without starving the holder.
// That connection is the request's tenant connection when there is one, so the
// tenancy the request selected still applies.
//
// The lock lives as long as the transaction:
//
//   - Postgres takes pg_advisory_xact_lock, released by commit or rollback.
//   - SQL Server takes sp_getapplock with @LockOwner='Transaction', released
//     the same way, in the engine's own database whichever one the
//     connection has switched to.
//   - MySQL has no transaction-scoped lock, so GET_LOCK is held by the session
//     and released right after the transaction ends, on a context of its own.
//     A release that fails discards the connection, because a pooled session
//     keeps its locks.
//
// What fn queues with core.AfterCommit runs once the write has let go of its
// lock and its connection, so the write itself holds neither while a query
// there waits for a connection, and the next writer of key may already be in.
//
// fn's error rolls the transaction back and is returned as it is. fn must not
// open a transaction of its own: Begin answers ErrNestedWriteLock.
//
// Called inside a serialized write, it takes the lock named key in that write's
// transaction and runs fn there. A write may ask again for a lock it holds. The
// outer write's commit or rollback decides both and ends both locks. Nothing fn
// wrote is rolled back alone, so the outer write has to return fn's error.
//
// Two writes that take the same two locks in opposite orders deadlock. The
// database refuses one of them, and MySQL sometimes both, with an error that
// wraps core.ErrServiceUnavailable and that sqlx.IsRetryableTxError recognizes.
//
// A deadlock over rows ends the write, because on MySQL and SQL Server the
// transaction is gone. So does any error an inner write returns that
// sqlx.IsRetryableTxError recognizes, a deadlock over a second lock among them.
// Every later query, inner write and WriteInTransaction is then refused, and the
// write fails in place of its commit. Only the whole write can be run again. The
// one deadlock this misses is that of a locking read on MySQL that is reported
// while its rows are read: fn has to return that error, or what it writes next
// commits alone.
//
// A second lock that is not granted in time leaves the inner fn unrun. The outer
// fn has to return that error, because Postgres cannot commit the write after it.
func SerializeWrite(ctx context.Context, pool DB, key string, fn func(context.Context) error) error {
	if w := currentWrite(ctx); w != nil {
		if err := w.lostTo(); err != nil {
			return err
		}
		if err := w.lock(ctx, key); err != nil {
			return w.innerEnded(fmt.Errorf("write lock %q: %w", key, err))
		}
		return w.innerEnded(fn(ctx))
	}
	return runWriteTx(ctx, pool, key, fn)
}

// WriteInTransaction runs fn in one transaction under SerializeWrite's rules
// but takes no lock: every query fn makes through this pool with the context
// it is handed runs in that transaction, on one connection, and Begin inside
// fn answers ErrNestedWriteLock. fn's error rolls back everything fn wrote.
//
// It is for a write of several statements that must land together and needs
// no ceiling held still. Called inside a serialized write, fn joins that
// write's transaction, and the outer write's commit or rollback decides it.
func WriteInTransaction(ctx context.Context, pool DB, fn func(context.Context) error) error {
	if w := currentWrite(ctx); w != nil {
		if err := w.lostTo(); err != nil {
			return err
		}
		return w.ran(fn(ctx))
	}
	return runWriteTx(ctx, pool, "", fn)
}

// runWriteTx runs fn in a transaction on the request's tenant connection or a
// pooled one, holding the write lock named key for the transaction's life. An
// empty key takes no lock.
func runWriteTx(ctx context.Context, pool DB, key string, fn func(context.Context) error) error {
	label := "write transaction"
	if key != "" {
		label = fmt.Sprintf("write lock %q", key)
	}
	conn, pin, err := tenantConn(ctx)
	if err != nil {
		return fmt.Errorf("%s: tenant conn: %w", label, err)
	}
	var own *sql.Conn
	letGo := sync.OnceFunc(func() {
		pin.sent()
		if own != nil {
			_ = own.Close()
		}
	})
	defer letGo()
	if conn == nil {
		own, err = pool.Conn(ctx)
		if err != nil {
			return fmt.Errorf("%s: conn: %w", label, err)
		}
		conn = own
	}
	engine := pool.Engine()
	dbName := ""
	if namer, ok := pool.(interface{ DatabaseName() string }); ok {
		dbName = namer.DatabaseName()
	}
	write := &openWrite{engine: engine, dbName: dbName}
	if key != "" && engine == "mysql" {
		name := writeLockName(dbName, key)
		if err := mysqlGetLock(ctx, conn, name); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		write.session = append(write.session, name)
	}
	unlock := sync.OnceFunc(func() { write.release(ctx, conn) })
	// Registered before the transaction's rollback, so it runs after it.
	defer unlock()

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("%s: begin: %w", label, err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		_ = tx.Rollback()
	}()

	write.tx = tx
	if engine != "mysql" {
		if err := write.lock(ctx, key); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}

	txCtx, runCommitted := core.WithCommitHooks(context.WithValue(ctx, writeTxKey{}, write))
	if err := fn(core.WithinTransaction(txCtx)); err != nil {
		return err
	}
	if err := write.lostTo(); err != nil {
		return err
	}
	if err := startCommit(ctx); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: commit: %w", label, err)
	}
	committed = true
	// What runs after the commit may query or take the same lock, so the write
	// lets go of both first: a pooled connection goes back, and the request's
	// can be borrowed.
	unlock()
	letGo()
	runCommitted(ctx)
	return nil
}

// lock takes the lock named key for the rest of the write's transaction. An
// empty key names none.
//
// Postgres and SQL Server are asked for a lock the write holds already. They
// grant it, and the transaction's end gives it back however often it was
// granted. Remembering it here instead would be wrong after a rollback to a
// savepoint, which gives back what Postgres granted since. MySQL counts each
// grant and keeps it through a rollback, so there it is taken once.
func (w *openWrite) lock(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	name := writeLockName(w.dbName, key)
	switch w.engine {
	case "mysql":
		w.mu.Lock()
		defer w.mu.Unlock()
		if slices.Contains(w.session, name) {
			return nil
		}
		if err := mysqlGetLock(ctx, w.tx, name); err != nil {
			return err
		}
		w.session = append(w.session, name)
		return nil
	case "mssql":
		return mssqlAppLock(ctx, w.tx, w.dbName, name)
	default:
		return postgresXactLock(ctx, w.tx, name)
	}
}

// release gives back the locks MySQL's session still holds.
func (w *openWrite) release(ctx context.Context, conn *sql.Conn) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, name := range slices.Backward(w.session) {
		// A failed release discards the connection, and every lock with it.
		if !mysqlReleaseLock(ctx, conn, name) {
			return
		}
	}
}

// savepoint runs fn so that a statement failing inside it leaves a serialized
// write's transaction usable. Postgres aborts the whole transaction on any
// failed statement, so without it a write that recovers from a failure, such
// as an insert that lost a race and reads the winner's row back, has every
// later statement refused. MySQL and SQL Server roll back only the statement,
// and take the savepoint all the same so the three behave alike. Outside a
// serialized write fn runs as it is, because each statement is its own
// transaction there.
//
// name must be a plain identifier: it is part of the statement.
func savepoint(ctx context.Context, engine, name string, fn func() error) error {
	tx := writeTx(ctx)
	if tx == nil {
		return fn()
	}
	set, undo, release := "SAVEPOINT "+name, "ROLLBACK TO SAVEPOINT "+name, "RELEASE SAVEPOINT "+name
	if engine == "mssql" {
		// SQL Server names a savepoint through SAVE TRANSACTION and has no
		// release: the savepoint ends with the transaction.
		set, undo, release = "SAVE TRANSACTION "+name, "ROLLBACK TRANSACTION "+name, ""
	}
	if _, err := tx.ExecContext(ctx, set); err != nil {
		return fmt.Errorf("savepoint %s: %w", name, err)
	}
	if err := fn(); err != nil {
		if _, undoErr := tx.ExecContext(ctx, undo); undoErr != nil {
			return errors.Join(err, fmt.Errorf("roll back to savepoint %s: %w", name, undoErr))
		}
		return err
	}
	if release != "" {
		if _, err := tx.ExecContext(ctx, release); err != nil {
			return fmt.Errorf("release savepoint %s: %w", name, err)
		}
	}
	return nil
}

// writeLockName is the lock's name on the server. It is a digest because MySQL
// caps a lock name at 64 characters and shares one namespace across every
// database on the server, so the engine's database is part of what is hashed.
func writeLockName(dbName, key string) string {
	sum := sha256.Sum256([]byte(dbName + "\x00" + key))
	return "lyeve_w_" + hex.EncodeToString(sum[:20])
}

// postgresXactLock waits for the transaction-scoped advisory lock. Advisory
// locks are keyed by a number, taken from the same digest as the name.
func postgresXactLock(ctx context.Context, tx *sql.Tx, name string) error {
	sum := sha256.Sum256([]byte(name))
	k := int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // the bits are the key, the sign is irrelevant
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", writeLockWait.Milliseconds())); err != nil {
		return fmt.Errorf("lock timeout: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", k); err != nil { //nolint:raw-tx-placeholder // the Postgres branch only
		var coded interface{ SQLState() string }
		if errors.As(err, &coded) && coded.SQLState() == "55P03" {
			return ErrWriteLockTimeout
		}
		return lockRefused(err)
	}
	return nil
}

// mssqlAppLock waits for the transaction-owned application lock.
// sp_getapplock answers through its return code: 0 and 1 are granted, -1 is
// the timeout, -3 a deadlock it was chosen to lose, anything else a refusal.
func mssqlAppLock(ctx context.Context, tx *sql.Tx, dbName, name string) error {
	proc := "sp_getapplock"
	if dbName != "" && safeDatabaseNameRe.MatchString(dbName) {
		// Application locks belong to the current database, and a tenant
		// connection has switched away from the engine's.
		proc = quoteMSSQLIdentifier(dbName) + ".sys.sp_getapplock"
	}
	var rc int
	err := tx.QueryRowContext(ctx,
		"DECLARE @rc INT; EXEC @rc = "+proc+" @Resource=@p1, @LockMode='Exclusive', @LockOwner='Transaction', @LockTimeout=@p2; SELECT @rc",
		name, writeLockWait.Milliseconds()).Scan(&rc)
	if err != nil {
		return fmt.Errorf("acquire: %w", err)
	}
	switch {
	case rc >= 0:
		return nil
	case rc == -1:
		return ErrWriteLockTimeout
	case rc == -3:
		// The procedure returns what a statement would have failed with, so
		// it is given that error for the retry helper to recognize.
		return lockRefused(mssql.Error{Number: 1205, Message: "sp_getapplock was chosen as the deadlock victim"})
	default:
		return fmt.Errorf("acquire: sp_getapplock returned %d", rc)
	}
}

// mysqlGetLock waits for the session lock, on the session q queries. GET_LOCK
// answers 1 when granted, 0 on the timeout and NULL on an error, and fails when
// the wait would close a circle of sessions that wait for each other.
func mysqlGetLock(ctx context.Context, q rowQuerier, name string) error {
	var got sql.NullInt64
	if err := q.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, int(writeLockWait.Seconds())).Scan(&got); err != nil {
		return lockRefused(err)
	}
	if !got.Valid || got.Int64 != 1 {
		return ErrWriteLockTimeout
	}
	return nil
}

// lockRefused wraps a failed request for a lock. A deadlock with another write
// is an outage the caller may retry, whichever database found it.
func lockRefused(err error) error {
	if sqlx.IsRetryableTxError(err) {
		return fmt.Errorf("acquire: deadlock with another write: %w: %w", core.ErrServiceUnavailable, err)
	}
	return fmt.Errorf("acquire: %w", err)
}

// rowQuerier is what a connection and a transaction on one share.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// mysqlReleaseLock gives the session lock back and reports whether it did. When
// that cannot be shown to have worked the connection is discarded, so the next
// borrower is never handed a session that still holds it.
func mysqlReleaseLock(ctx context.Context, conn *sql.Conn, name string) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeLockRelease)
	defer cancel()
	var released sql.NullInt64
	err := conn.QueryRowContext(rctx, "SELECT RELEASE_LOCK(?)", name).Scan(&released)
	if err == nil && released.Valid && released.Int64 == 1 {
		return true
	}
	slog.WarnContext(ctx, "write lock: release failed, discarding the connection", "err", err)
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	return false
}
