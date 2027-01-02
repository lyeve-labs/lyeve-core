package core

import (
	"context"
	"sync"
)

// WriteSerializer is implemented by a host that can run a write under an
// exclusive lock every replica of the install honors. It is what keeps a
// ceiling a ceiling: a count read before an insert lets two writes at the
// limit both pass, and a count read under the lock cannot.
//
// fn runs inside one transaction on one connection, and the lock lasts until
// that transaction commits or rolls back. Every query fn makes through Querier
// with the context it is handed runs in that transaction, so a store needs no
// change to take part. fn must not open a transaction of its own, and a Begin
// inside it is refused. fn's error rolls everything back and is returned as it
// is. A lock that cannot be had in time wraps ErrServiceUnavailable, which
// httpx.StatusFor and httpx.StoreStatusFor both answer as 503.
//
// Only Querier with the context fn is handed reaches the transaction. These
// run outside the lock, on connections of their own, and see nothing fn has
// not committed:
//
//   - QuerierRO, which may also read a replica
//   - a connection taken from the pool directly
//   - the admin querier
//   - a goroutine fn starts, and any query made with a context other than
//     the one fn is handed
//
// So the count a ceiling checks inside fn must read through
// host.Querier(ctx), with that ctx. A count read any other way is the
// unserialized count the lock exists to replace.
//
// A SerializeWrite inside fn, with the context fn is handed, takes a second
// lock for the rest of the same transaction and runs its own fn there. A write
// may ask again for a key it holds. The outer write decides both: its commit
// makes both durable, its rollback undoes both, and the two locks end with it.
// Nothing the inner fn wrote is rolled back alone, so the outer fn has to return
// the inner one's error.
//
// Take several locks in one order everywhere, and the one most writes want
// last, because a write that waits for its second lock holds the first. Two
// writes that take the same two in opposite orders deadlock, and the database
// refuses one of them, or both, with an error the mappers above answer as 503.
//
// Retry the outer write, and nothing inside it. A deadlock over rows or over a
// second lock ends the whole write. The outer write then fails, with one
// exception that fn has to cover: MySQL can report the deadlock of a locking
// read (FOR UPDATE, FOR SHARE) while its rows are read. fn must return the error
// of such a read, because after it MySQL commits each statement alone. A second
// lock that is not granted in time leaves the inner fn unrun, and the outer fn
// has to return that error too.
//
// key names what is serialized and the host adds nothing to it. Name it by
// the owner and the scope, such as "flow.flows:" plus the tenant for a
// per-tenant ceiling, so two plugins never share a lock by accident.
type WriteSerializer interface {
	SerializeWrite(ctx context.Context, key string, fn func(ctx context.Context) error) error
}

// SerializeWrite runs fn under host's write lock named key. A host that
// cannot take one runs fn directly, which only a host built outside the
// runtime does: the engine host and the plugintest hosts all serialize.
func SerializeWrite(ctx context.Context, host any, key string, fn func(ctx context.Context) error) error {
	if s, ok := host.(WriteSerializer); ok {
		return s.SerializeWrite(ctx, key, fn)
	}
	return fn(ctx)
}

// SerializeWrite forwards to inner if it can serialize, and runs fn directly
// otherwise. The lock grants nothing a plugin could not already do with its
// own writes, so no capability gates it.
func (h *ScopedHost) SerializeWrite(ctx context.Context, key string, fn func(ctx context.Context) error) error {
	return SerializeWrite(ctx, h.inner, key, fn)
}

type inTransactionKey struct{}

// WithinTransaction marks ctx as carrying a transaction that every query made
// through Querier with it joins. The host sets it for the fn a serialized
// write runs, so a helper that would retry a statement on its own knows the
// statement is part of a larger unit it cannot restart.
func WithinTransaction(ctx context.Context) context.Context {
	return context.WithValue(ctx, inTransactionKey{}, true)
}

// InTransaction reports whether ctx was marked by WithinTransaction.
func InTransaction(ctx context.Context) bool {
	in, _ := ctx.Value(inTransactionKey{}).(bool)
	return in
}

type afterCommitKey struct{}

// commitHooks holds what runs once a transaction on a context commits.
type commitHooks struct {
	mu  sync.Mutex
	fns []func(context.Context)
}

// WithCommitHooks marks ctx as carrying a transaction whose commit runs what
// AfterCommit queues on it. The host calls it for the fn a serialized write
// runs, and calls run with the context the write started with once the
// transaction has committed. A rollback never calls run, so nothing queued
// runs.
func WithCommitHooks(ctx context.Context) (txCtx context.Context, run func(context.Context)) {
	hooks := &commitHooks{}
	run = func(ctx context.Context) {
		hooks.mu.Lock()
		fns := hooks.fns
		hooks.fns = nil
		hooks.mu.Unlock()
		for _, fn := range fns {
			fn(ctx)
		}
	}
	return context.WithValue(ctx, afterCommitKey{}, hooks), run
}

// AfterCommit runs fn once the transaction ctx carries commits, and never
// when it rolls back. A ctx that carries no transaction runs fn at once. So a
// writer that joins a serialized write announces its write, and drops what it
// cached, only once the write is durable, and a writer outside one behaves
// as before.
//
// fn is handed the context the serialized write started with, which carries
// no transaction, so what it queries commits on its own. The write has let go
// of its lock and its connection by then. Outside a request, or on a detached
// context, give such a query a deadline, because the wait for a pooled
// connection has no bound of its own there.
func AfterCommit(ctx context.Context, fn func(context.Context)) {
	hooks, _ := ctx.Value(afterCommitKey{}).(*commitHooks)
	if hooks == nil {
		fn(ctx)
		return
	}
	hooks.mu.Lock()
	hooks.fns = append(hooks.fns, fn)
	hooks.mu.Unlock()
}
