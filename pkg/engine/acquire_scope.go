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
type AcquireScope struct {
	bound   atomic.Int64 // nanoseconds
	refused atomic.Bool
	shed    atomic.Bool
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
	s := &AcquireScope{}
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
// scope. The work then waits for a connection on its own terms, and a refusal
// it meets is not charged to a request that has already answered.
func Detach(ctx context.Context) context.Context {
	return context.WithValue(context.WithoutCancel(ctx), acquireScopeKey{}, (*AcquireScope)(nil))
}

// Detached reports whether ctx came from Detach, so a caller that would
// give a request a scope leaves work that outlived its request without one.
func Detached(ctx context.Context) bool {
	s, ok := ctx.Value(acquireScopeKey{}).(*AcquireScope)
	return ok && s == nil
}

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

// Shedding reports whether the load shedder shortened this scope's bound.
func (s *AcquireScope) Shedding() bool { return s.shed.Load() }

// MarkRefused records that an acquire in this scope was refused, and reports
// whether it is the first.
func (s *AcquireScope) MarkRefused() bool { return s.refused.CompareAndSwap(false, true) }

// Refused reports whether an acquire in this scope was refused.
func (s *AcquireScope) Refused() bool { return s.refused.Load() }
