package engine

import (
	"context"
	"sync/atomic"
	"time"
)

// AcquireScope is one request's terms with the database pool: how long each
// of its acquires may wait for a connection, and whether one was already
// refused. Only a request carries one. Work with no scope, such as a
// scheduled job or a hook that outlived its request, waits for a connection
// as long as its own context allows.
//
// A scope lasts as long as the request's handler. Work the handler leaves
// running past its return, on a context derived from the request's with
// context.WithoutCancel, finds the scope ended and waits on its own terms.
type AcquireScope struct {
	limit   time.Duration
	bound   atomic.Int64 // nanoseconds
	refused atomic.Bool
	shed    atomic.Bool
	ended   atomic.Bool
	kept    atomic.Bool
}

type acquireScopeKey struct{}

// WithAcquireScope returns ctx carrying a scope whose acquires wait at most
// bound. A scope already on ctx is returned as it is, so the middleware that
// answers a refusal and the load shedder that shortens the wait share one
// scope in whichever order they run.
func WithAcquireScope(ctx context.Context, bound time.Duration) (context.Context, *AcquireScope) {
	if s := AcquireScopeFrom(ctx); s != nil {
		return ctx, s
	}
	s := &AcquireScope{limit: bound}
	s.bound.Store(int64(bound))
	return context.WithValue(ctx, acquireScopeKey{}, s), s
}

// AcquireScopeFrom returns the scope on ctx, or nil when ctx carries none.
func AcquireScopeFrom(ctx context.Context) *AcquireScope {
	s, _ := ctx.Value(acquireScopeKey{}).(*AcquireScope)
	return s
}

// Detach returns a context for work that outlives the request ctx belongs
// to: it keeps ctx's values, is not canceled with it, and carries no acquire
// scope, no write bound, none of the request's database session and no
// transaction of a serialized write. The work then waits for a connection on
// its own terms and commits on its own, a refusal it meets is not charged to
// a request that has already answered, and a refusal the request met is not
// handed to it. Its queries run on pooled connections in the engine's
// database, where every table the engine stores keeps tenants apart by its
// tenant_id column. Work that needs the tenant's own session, such as a hook,
// uses DetachTask.
func Detach(ctx context.Context) context.Context {
	ctx, _ = detach(ctx, false)
	return ctx
}

// DetachTask is Detach for one piece of work with an end, such as an async
// hook. The context it returns opens a tenant session of its own on first
// use, the way the request's did, and release closes it. Call release when
// the work ends.
func DetachTask(ctx context.Context) (detached context.Context, release func()) {
	return detach(ctx, true)
}

// DetachOnHeldConn is Detach for a short piece of work the request waits for,
// such as recording an event in a hook. While the request holds a tenant
// connection, the work's queries run on it, so the request does not wait for
// a second one while it keeps the first from everybody else. The connection
// must be idle: when the request holds none, or is in the middle of a
// transaction or a result on it, the context is the one Detach returns and
// its queries take a pooled connection on their own terms.
//
// Either way the tenant stays, the work is not canceled with the request, and
// a refusal it meets is not charged to the request. Give the context a
// deadline, because nothing else bounds its wait. Call release when the work
// ends and before the request does, and do not use the context after it. A
// lent connection nobody released is closed when the request ends, and the
// work on it is canceled.
func DetachOnHeldConn(ctx context.Context) (detached context.Context, release func()) {
	if f := sessionLender.Load(); f != nil {
		if lent, giveBack, ok := (*f)(withoutRequestTerms(ctx)); ok {
			return lent, giveBack
		}
	}
	return detach(ctx, false)
}

// withoutRequestTerms takes the request's cancellation, acquire scope and
// write bound off ctx.
func withoutRequestTerms(ctx context.Context) context.Context {
	ctx = context.WithValue(context.WithoutCancel(ctx), acquireScopeKey{}, (*AcquireScope)(nil))
	return context.WithValue(ctx, writeBoundKey{}, (*WriteBound)(nil))
}

func detach(ctx context.Context, own bool) (context.Context, func()) {
	ctx = withoutRequestTerms(ctx)
	if f := sessionDetacher.Load(); f != nil {
		return (*f)(ctx, own)
	}
	return ctx, func() {}
}

// SessionDetacher takes a request's database session off ctx. With own set it
// gives ctx a session of its own, opened on first use, and returns the
// function that closes it.
type SessionDetacher func(ctx context.Context, own bool) (context.Context, func())

// SessionLender lends the idle database session ctx holds: a context whose
// queries run on it, and the function that gives it back. ok is false when
// there is none to lend.
type SessionLender func(ctx context.Context) (lent context.Context, giveBack func(), ok bool)

var (
	sessionDetacher atomic.Pointer[SessionDetacher]
	sessionLender   atomic.Pointer[SessionLender]
)

// SetSessionDetacher installs f for Detach and DetachTask. The database
// layer, which owns the request's session, installs it once at start.
// pkg/engine cannot import that layer, which is why it is installed rather
// than called.
func SetSessionDetacher(f SessionDetacher) { sessionDetacher.Store(&f) }

// SetSessionLender installs f for DetachOnHeldConn, the way
// SetSessionDetacher installs the detacher.
func SetSessionLender(f SessionLender) { sessionLender.Store(&f) }

// Detached reports whether ctx came from Detach, so a caller that would
// give a request a scope leaves work that outlived its request without one.
func Detached(ctx context.Context) bool {
	s, ok := ctx.Value(acquireScopeKey{}).(*AcquireScope)
	return ok && s == nil
}

// KeepAnswer has the request's own server error sent when the pool refused it
// or its write bound ended it, in place of the busy answer. A handler calls it
// when the request has already stored something its answer names.
func (s *AcquireScope) KeepAnswer() {
	if s != nil {
		s.kept.Store(true)
	}
}

// AnswerKept reports whether KeepAnswer was called.
func (s *AcquireScope) AnswerKept() bool { return s.kept.Load() }

// Shed lowers the scope's bound to d when d is shorter, and marks the scope
// as shortened by the load shedder.
func (s *AcquireScope) Shed(d time.Duration) {
	s.shed.Store(true)
	for {
		cur := s.bound.Load()
		if int64(d) >= cur || s.bound.CompareAndSwap(cur, int64(d)) {
			return
		}
	}
}

// Bound is how long an acquire in this scope waits before it is refused.
func (s *AcquireScope) Bound() time.Duration { return time.Duration(s.bound.Load()) }

// Limit is the bound the scope was made with, before the load shedder
// shortened it.
func (s *AcquireScope) Limit() time.Duration { return s.limit }

// End marks the request's handler as returned. Acquires on the scope then
// wait as if there were none.
func (s *AcquireScope) End() { s.ended.Store(true) }

// Ended reports whether End was called.
func (s *AcquireScope) Ended() bool { return s.ended.Load() }

// Shedding reports whether the load shedder shortened this scope's bound.
func (s *AcquireScope) Shedding() bool { return s.shed.Load() }

// MarkRefused records that an acquire in this scope was refused, and reports
// whether it is the first.
func (s *AcquireScope) MarkRefused() bool { return s.refused.CompareAndSwap(false, true) }

// Refused reports whether an acquire in this scope was refused.
func (s *AcquireScope) Refused() bool { return s.refused.Load() }
