package engine

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// ErrWriteBound is the cause a write request's context ends with when its
// bound cut the work before any of it committed. It wraps
// context.DeadlineExceeded, so a caller that reads context.Cause sees a
// deadline.
var ErrWriteBound = fmt.Errorf("write bound reached before the commit: %w", context.DeadlineExceeded)

type writeBoundState int

const (
	boundArmed     writeBoundState = iota
	boundCut                       // the bound ended the work, nothing committed
	boundCommitted                 // a commit started, the request runs to its end
	boundReleased                  // the handler or the work set its own terms
	boundEnded                     // the handler returned
)

// WriteBound is one write request's terms with the listener's write timeout.
// The listener cuts a response that is still being written when its timeout
// passes, and the work behind it keeps running, so a write that commits late
// answers nothing true. The bound ends the request's work before that, while
// nothing has committed, and the request answers a refusal its client may
// retry. Once a commit starts the bound is lifted for the rest of the
// request: the commit finishes and its answer is given time to go out.
//
// Only a write request served by a listener with a write timeout carries a
// bound. A nil *WriteBound is valid and does nothing.
type WriteBound struct {
	mu       sync.Mutex
	state    writeBoundState
	timer    *time.Timer
	cancel   context.CancelCauseFunc
	window   time.Duration
	deadline func(time.Time) error
}

type writeBoundKey struct{}

// WithWriteBound returns ctx carrying a bound that ends the work at bound
// unless a commit starts first. window is the listener's write timeout, which
// the answer gets again once a commit started. deadline moves the response's
// write deadline.
func WithWriteBound(ctx context.Context, bound, window time.Duration, deadline func(time.Time) error) (context.Context, *WriteBound) {
	ctx, cancel := context.WithCancelCause(ctx)
	b := &WriteBound{cancel: cancel, window: window, deadline: deadline}
	b.timer = time.AfterFunc(bound, b.cut)
	return context.WithValue(ctx, writeBoundKey{}, b), b
}

// WriteBoundFrom returns the bound on ctx, or nil when ctx carries none.
func WriteBoundFrom(ctx context.Context) *WriteBound {
	b, _ := ctx.Value(writeBoundKey{}).(*WriteBound)
	return b
}

// The lock makes the cut and a commit's start exclusive: a commit that won
// the lock runs with no cancel to come, and one that lost it finds the
// context already canceled.
func (b *WriteBound) cut() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != boundArmed {
		return
	}
	b.state = boundCut
	b.cancel(ErrWriteBound)
}

// StartCommit lifts the bound on ctx for a commit about to start, so the
// commit is not canceled partway and the rest of the request runs to its
// end. It answers ErrWriteBound when the bound already cut the request, and
// the commit must then not start. Call it right before a transaction commits
// and before a statement that commits on its own.
func StartCommit(ctx context.Context) error { return WriteBoundFrom(ctx).StartCommit() }

// StartCommit is the package's StartCommit for a bound read earlier, such as
// when a transaction began.
func (b *WriteBound) StartCommit() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case boundCut:
		return ErrWriteBound
	case boundArmed:
		b.timer.Stop()
		b.state = boundCommitted
	}
	return nil
}

// CommitPending reports whether the request ctx belongs to is still under
// its bound with nothing committed, which is when a statement that commits
// on its own has to lift it first.
func CommitPending(ctx context.Context) bool {
	b := WriteBoundFrom(ctx)
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == boundArmed
}

// ReleaseWriteBound lifts the bound on ctx for work that runs past the
// listener's write timeout by design, and clears the response's write
// deadline so its answer still goes out. The work keeps the request's
// cancellation and needs a bound of its own.
func ReleaseWriteBound(ctx context.Context) {
	b := WriteBoundFrom(ctx)
	if b.Release() {
		_ = b.deadline(time.Time{}) // err suppressed: the work is unaffected, only its answer may be cut
	}
}

// Release lifts the bound because the handler took the response's write
// deadline into its own hands. It reports whether the bound was lifted here:
// false when it already cut the request, or a commit or an earlier release
// lifted it.
func (b *WriteBound) Release() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case boundArmed:
		b.timer.Stop()
	case boundCommitted:
	default:
		return false
	}
	b.state = boundReleased
	return true
}

// Answering gives a committed request's answer the listener's whole write
// timeout from the moment it starts, however long the work after the commit
// ran. Called when the response's status is written.
func (b *WriteBound) Answering() {
	if b == nil {
		return
	}
	b.mu.Lock()
	committed := b.state == boundCommitted
	b.mu.Unlock()
	if committed {
		_ = b.deadline(time.Now().Add(b.window)) // err suppressed: the answer then keeps the deadline it had
	}
}

// Cut reports whether the bound ended the request's work.
func (b *WriteBound) Cut() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == boundCut
}

// End stops the bound once the handler has returned. Work the handler left
// running is neither cut nor lifted by it afterward.
func (b *WriteBound) End() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timer.Stop()
	if b.state != boundCut {
		b.state = boundEnded
	}
}
