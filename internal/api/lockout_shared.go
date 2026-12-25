package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// sharedLockoutKeyspace prefixes every key the shared lockouts write. The
// backend is the one the refresh-token store uses, so the prefix keeps the two
// from ever reading each other's records.
const sharedLockoutKeyspace = "lockout:"

// maxCounterCASAttempts bounds the compare-and-set retry loop. Each retry
// means another replica wrote the same counter between our read and our
// write, so a handful is plenty. Running out is reported as an error rather
// than dropping the failure silently.
const maxCounterCASAttempts = 16

// flightTTL is how long a count of checks in flight lives from the move that
// created it. Later moves keep that expiry, so a check that never settles, as
// when its replica stops during the compare, holds the count up at most this
// long however many attempts follow. The expiry can also lapse while checks
// are still in flight. The count then starts again from zero, and their
// later moves out of flight take from the checks counted since, never below
// zero. That makes the count read low until those checks settle, which only
// shortens a wait.
const flightTTL = time.Minute

// flightRetryPause is the first pause after a move out of flight loses a
// compare-and-set. Each pause doubles up to flightRetryPauseMax, so a burst
// of settling checks does not retry against the backend back to back.
const (
	flightRetryPause    = time.Millisecond
	flightRetryPauseMax = 20 * time.Millisecond
)

// errCounterContended is returned when every compare-and-set attempt lost.
var errCounterContended = errors.New("lockout counter: compare-and-set kept losing to concurrent writers")

// windowCounter is an attempt counter kept in a shared cache backend. Each key
// holds "count:windowStartUnixNano" and expires when its window does, so a
// window opens at the first attempt and closes a fixed time later, exactly as
// the in-process counters behave. Increments use compare-and-set when the
// backend offers it, which is what makes two replicas counting at the same
// instant both count, and what lets the limit be checked in the same write.
type windowCounter struct {
	backend core.CacheBackend
}

type windowState struct {
	count int64
	start int64 // unix nanos of the first failure in the window
}

func (s windowState) encode() []byte {
	return []byte(strconv.FormatInt(s.count, 10) + ":" + strconv.FormatInt(s.start, 10))
}

func decodeWindowState(b []byte) (windowState, bool) {
	i := bytes.IndexByte(b, ':')
	if i <= 0 {
		return windowState{}, false
	}
	count, err1 := strconv.ParseInt(string(b[:i]), 10, 64)
	start, err2 := strconv.ParseInt(string(b[i+1:]), 10, 64)
	if err1 != nil || err2 != nil || count < 0 {
		return windowState{}, false
	}
	return windowState{count: count, start: start}, true
}

// unreachable reports whether a failed Get means the backend could not be
// reached rather than the key being absent. core.CacheBackend.Get returns one
// opaque error for both, so the backend is asked directly: one that answers a
// ping is up, and the Get that failed against it was a miss.
func (c windowCounter) unreachable(ctx context.Context) bool {
	if p, ok := c.backend.(interface{ Ping(context.Context) error }); ok {
		return p.Ping(ctx) != nil
	}
	return c.backend.Set(ctx, sharedLockoutKeyspace+"health", []byte("1"), 30*time.Second) != nil
}

// read returns the raw stored bytes and the decoded state. present is false
// for a missing key and for a value that does not decode. Raw is still
// returned in the second case so a compare-and-set can replace it.
func (c windowCounter) read(ctx context.Context, key string) (raw []byte, st windowState, present bool, err error) {
	raw, err = c.backend.Get(ctx, key)
	if err != nil {
		if c.unreachable(ctx) {
			return nil, windowState{}, false, fmt.Errorf("read lockout counter: %w", err)
		}
		return nil, windowState{}, false, nil
	}
	st, present = decodeWindowState(raw)
	return raw, st, present, nil
}

// current returns the failure count of the window still open at now, or zero.
func (c windowCounter) current(ctx context.Context, key string, window time.Duration, now time.Time) (windowState, error) {
	_, st, present, err := c.read(ctx, key)
	if err != nil || !present {
		return windowState{}, err
	}
	if now.UnixNano()-st.start > int64(window) {
		return windowState{}, nil
	}
	return st, nil
}

// reserve counts one attempt unless the open window already holds limit, and
// returns the window's state and whether the attempt was counted. The limit is
// read from the value the compare-and-set replaces, so of many concurrent
// callers on any replica only limit are counted. A backend without
// compare-and-set is read and then written, which concurrent callers can both
// pass.
func (c windowCounter) reserve(ctx context.Context, key string, window time.Duration, limit int) (windowState, bool, error) {
	cas, hasCAS := c.backend.(auth.CASBackend)
	for attempt := 0; attempt < maxCounterCASAttempts; attempt++ {
		raw, st, present, err := c.read(ctx, key)
		if err != nil {
			return windowState{}, false, err
		}
		now := time.Now().UnixNano()
		if !present || now-st.start > int64(window) {
			st = windowState{start: now}
		}
		if st.count >= int64(limit) {
			return st, false, nil
		}
		st.count++
		// The key must die with its window, not a full window after the
		// latest failure, or a steady trickle of attempts would keep the
		// window open forever.
		ttl := time.Duration(int64(window) - (now - st.start))
		if ttl <= 0 {
			ttl = window
		}
		next := st.encode()
		if !hasCAS {
			if err := c.backend.Set(ctx, key, next, ttl); err != nil {
				return windowState{}, false, fmt.Errorf("write lockout counter: %w", err)
			}
			return st, true, nil
		}
		err = cas.CompareAndSet(ctx, key, raw, next, ttl)
		if err == nil {
			return st, true, nil
		}
		// A lost race is the common failure and is retried. Backends report
		// it with their own sentinel, so anything that is not a reachability
		// failure is treated as one.
		if !errors.Is(err, auth.ErrCASFailed) && c.unreachable(ctx) {
			return windowState{}, false, fmt.Errorf("write lockout counter: %w", err)
		}
	}
	return windowState{}, false, errCounterContended
}

// release gives back one attempt counted in the window that opened at start.
// A window that has closed or been replaced since is left as it is, and the
// count never goes below zero. The decrement is a compare-and-set from the
// stored value, so it takes back exactly one attempt however many replicas
// write at once.
func (c windowCounter) release(ctx context.Context, key string, window time.Duration, start int64) error {
	cas, hasCAS := c.backend.(auth.CASBackend)
	for attempt := 0; attempt < maxCounterCASAttempts; attempt++ {
		raw, st, present, err := c.read(ctx, key)
		if err != nil {
			return err
		}
		ttl := time.Duration(int64(window) - (time.Now().UnixNano() - st.start))
		if !present || st.start != start || st.count == 0 || ttl <= 0 {
			return nil
		}
		st.count--
		next := st.encode()
		if !hasCAS {
			if err := c.backend.Set(ctx, key, next, ttl); err != nil {
				return fmt.Errorf("write lockout counter: %w", err)
			}
			return nil
		}
		err = cas.CompareAndSet(ctx, key, raw, next, ttl)
		if err == nil {
			return nil
		}
		if !errors.Is(err, auth.ErrCASFailed) && c.unreachable(ctx) {
			return fmt.Errorf("write lockout counter: %w", err)
		}
	}
	return errCounterContended
}

// add moves the count stored at key by delta, never below zero, and returns
// the count after the move. A delta of zero only reads it. The value is
// "count:expiry", and the expiry is set by the move that finds no live count,
// ttl after it, and kept by every later move. A missing, unreadable or
// expired value reads as zero.
//
// A move down retries a lost compare-and-set, with a growing pause, until
// ctx ends rather than giving up after maxCounterCASAttempts. A lost
// decrement would hold the count up for every attempt until the expiry.
func (c windowCounter) add(ctx context.Context, key string, delta int, ttl time.Duration) (int, error) {
	cas, hasCAS := c.backend.(auth.CASBackend)
	pause := flightRetryPause
	for attempt := 0; attempt < maxCounterCASAttempts || delta < 0; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("write in-flight count: %w", err)
		}
		raw, err := c.backend.Get(ctx, key)
		if err != nil {
			if c.unreachable(ctx) {
				return 0, fmt.Errorf("read in-flight count: %w", err)
			}
			raw = nil
		}
		now := time.Now().UnixNano()
		st, ok := decodeWindowState(raw)
		// st.start holds the expiry in this value.
		if !ok || st.start <= now {
			st = windowState{start: now + int64(ttl)}
		}
		if delta == 0 {
			return int(st.count), nil
		}
		st.count = max(st.count+int64(delta), 0)
		next := st.encode()
		left := time.Duration(st.start - now)
		if !hasCAS {
			if err := c.backend.Set(ctx, key, next, left); err != nil {
				return 0, fmt.Errorf("write in-flight count: %w", err)
			}
			return int(st.count), nil
		}
		err = cas.CompareAndSet(ctx, key, raw, next, left)
		if err == nil {
			return int(st.count), nil
		}
		if !errors.Is(err, auth.ErrCASFailed) && c.unreachable(ctx) {
			return 0, fmt.Errorf("write in-flight count: %w", err)
		}
		if delta < 0 {
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
			pause = min(2*pause, flightRetryPauseMax)
		}
	}
	return 0, errCounterContended
}

// SharedLockout is the password-login failure tracker backed by a shared
// cache backend. Every replica pointed at the same backend reads and writes
// the same counter, so the attempt limit is one limit for the deployment and
// a restart does not lift a lockout.
type SharedLockout struct {
	counter windowCounter
	window  time.Duration
}

// NewSharedLockout returns a lockout checker that keeps its counters in
// backend. A zero window falls back to DefaultLockoutWindow.
func NewSharedLockout(backend core.CacheBackend, window time.Duration) *SharedLockout {
	if window <= 0 {
		window = DefaultLockoutWindow
	}
	return &SharedLockout{counter: windowCounter{backend: backend}, window: window}
}

func (l *SharedLockout) key(userID uuid.UUID) string {
	return sharedLockoutKeyspace + "login:" + userID.String()
}

// ReserveAttempt counts one password attempt against the user before the
// password is checked, unless the window already holds limit attempts, and
// returns the reservation and whether the attempt was counted. Losing every
// compare-and-set is an error, which the handlers treat as a refusal.
func (l *SharedLockout) ReserveAttempt(ctx context.Context, userID uuid.UUID, limit int) (Reservation, bool, error) {
	st, ok, err := l.counter.reserve(ctx, l.key(userID), l.window, limit)
	return Reservation{Count: int(st.count), window: st.start}, ok, err
}

// ReleaseAttempt gives back one attempt reserved in the user's window.
func (l *SharedLockout) ReleaseAttempt(ctx context.Context, userID uuid.UUID, r Reservation) error {
	return l.counter.release(ctx, l.key(userID), l.window, r.window)
}

// AddInFlight moves the key's count of checks in flight by delta, never
// below zero, and returns the count after the move. A delta of zero reads it.
// Every replica reads and writes the same count.
func (l *SharedLockout) AddInFlight(ctx context.Context, key uuid.UUID, delta int) (int, error) {
	return l.counter.add(ctx, sharedLockoutKeyspace+"flight:"+key.String(), delta, flightTTL)
}

// MFALockoutChecker enforces the MFA verification limits: a per-user failure
// cap, a per-challenge attempt cap, and single use of a challenge token.
// AuthHandler holds the in-process implementation by default and the shared
// one when the runtime has a distributed backend.
type MFALockoutChecker interface {
	CheckMFALockout(ctx context.Context, userID uuid.UUID) (bool, error)
	// ReserveMFAAttempt counts one code attempt against the user before the
	// code is checked, and reports false without counting once the cap is
	// reached.
	ReserveMFAAttempt(ctx context.Context, userID uuid.UUID) (Reservation, bool, error)
	// ReleaseMFAAttempt gives back one reserved attempt whose code verified,
	// or was never judged because the store failed while spending it.
	ReleaseMFAAttempt(ctx context.Context, userID uuid.UUID, r Reservation) error
	// ReserveChallengeAttempt spends one of the challenge's attempts, and
	// reports false without spending once they are used up.
	ReserveChallengeAttempt(ctx context.Context, challengeHash string) (bool, error)
	// IsJTIUsed reports whether a challenge token id was already consumed.
	// When the state cannot be read it returns true with the error, so a
	// caller that only looks at the bool still refuses the token.
	IsJTIUsed(ctx context.Context, jti string) (bool, error)
	// MarkJTIUsed records a challenge token id as consumed and reports
	// whether this call recorded it. Of two calls for one id only one gets
	// true, so a caller that spends the challenge on true completes it once.
	MarkJTIUsed(ctx context.Context, jti string) (bool, error)
}

// processMFALockout adapts InMemoryMFALockout to MFALockoutChecker.
type processMFALockout struct {
	mem *InMemoryMFALockout
}

func (p processMFALockout) CheckMFALockout(_ context.Context, userID uuid.UUID) (bool, error) {
	return p.mem.CheckMFALockout(userID)
}

func (p processMFALockout) ReserveMFAAttempt(_ context.Context, userID uuid.UUID) (Reservation, bool, error) {
	r, ok := p.mem.ReserveMFAAttempt(userID)
	return r, ok, nil
}

func (p processMFALockout) ReleaseMFAAttempt(_ context.Context, userID uuid.UUID, r Reservation) error {
	p.mem.ReleaseMFAAttempt(userID, r)
	return nil
}

func (p processMFALockout) ReserveChallengeAttempt(_ context.Context, challengeHash string) (bool, error) {
	return p.mem.ReserveChallengeAttempt(challengeHash), nil
}

func (p processMFALockout) IsJTIUsed(_ context.Context, jti string) (bool, error) {
	return p.mem.IsJTIUsed(jti), nil
}

func (p processMFALockout) MarkJTIUsed(_ context.Context, jti string) (bool, error) {
	return p.mem.MarkJTIUsed(jti), nil
}

// SharedMFALockout is the MFA limiter backed by a shared cache backend, with
// the same limits as InMemoryMFALockout. The used-token set lives there too,
// so a challenge consumed on one replica is refused on every other.
type SharedMFALockout struct {
	counter              windowCounter
	maxAttempts          int
	window               time.Duration
	maxChallengeAttempts int
}

// NewSharedMFALockout returns an MFA limiter that keeps its state in backend.
// Zero limits fall back to the package defaults.
func NewSharedMFALockout(backend core.CacheBackend, maxAttempts int, window time.Duration) *SharedMFALockout {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMFAVerifyMaxAttempts
	}
	if window <= 0 {
		window = DefaultMFALockoutWindow
	}
	return &SharedMFALockout{
		counter:              windowCounter{backend: backend},
		maxAttempts:          maxAttempts,
		window:               window,
		maxChallengeAttempts: DefaultMFAChallengeMaxAttempts,
	}
}

func (l *SharedMFALockout) userKey(userID uuid.UUID) string {
	return sharedLockoutKeyspace + "mfa:user:" + userID.String()
}

func (l *SharedMFALockout) challengeKey(challengeHash string) string {
	return sharedLockoutKeyspace + "mfa:challenge:" + challengeHash
}

func (l *SharedMFALockout) jtiKey(jti string) string {
	return sharedLockoutKeyspace + "mfa:jti:" + jti
}

// CheckMFALockout reports whether the user has reached the failure cap.
func (l *SharedMFALockout) CheckMFALockout(ctx context.Context, userID uuid.UUID) (bool, error) {
	st, err := l.counter.current(ctx, l.userKey(userID), l.window, time.Now())
	if err != nil {
		return false, err
	}
	return st.count >= int64(l.maxAttempts), nil
}

// ReserveMFAAttempt counts one code attempt against the user unless the
// failure cap is reached.
func (l *SharedMFALockout) ReserveMFAAttempt(ctx context.Context, userID uuid.UUID) (Reservation, bool, error) {
	st, ok, err := l.counter.reserve(ctx, l.userKey(userID), l.window, l.maxAttempts)
	return Reservation{Count: int(st.count), window: st.start}, ok, err
}

// ReleaseMFAAttempt gives back one attempt reserved in the user's window.
func (l *SharedMFALockout) ReleaseMFAAttempt(ctx context.Context, userID uuid.UUID, r Reservation) error {
	return l.counter.release(ctx, l.userKey(userID), l.window, r.window)
}

// ReserveChallengeAttempt spends one of the challenge's attempts unless they
// are used up.
func (l *SharedMFALockout) ReserveChallengeAttempt(ctx context.Context, challengeHash string) (bool, error) {
	_, ok, err := l.counter.reserve(ctx, l.challengeKey(challengeHash), challengeTokenTTL, l.maxChallengeAttempts)
	return ok, err
}

// IsJTIUsed reports whether the challenge token id was consumed. An
// unreadable state answers true: an outage must not reopen a used token.
func (l *SharedMFALockout) IsJTIUsed(ctx context.Context, jti string) (bool, error) {
	_, err := l.counter.backend.Get(ctx, l.jtiKey(jti))
	if err == nil {
		return true, nil
	}
	if l.counter.unreachable(ctx) {
		return true, fmt.Errorf("read used challenge: %w", err)
	}
	return false, nil
}

// MarkJTIUsed records the challenge token id as consumed for the lifetime of
// a challenge token, after which the token has expired on its own. A backend
// with compare-and-set creates the key only when it is absent, so one replica
// wins. Any refusal from a reachable backend is read as a lost race, since
// backends report a lost compare-and-set with their own sentinels. A backend
// without compare-and-set is read and then written, which two replicas can
// both pass at the same instant.
func (l *SharedMFALockout) MarkJTIUsed(ctx context.Context, jti string) (bool, error) {
	key := l.jtiKey(jti)
	if cas, ok := l.counter.backend.(auth.CASBackend); ok {
		err := cas.CompareAndSet(ctx, key, nil, []byte("1"), challengeTokenTTL)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, auth.ErrCASFailed) && l.counter.unreachable(ctx) {
			return false, fmt.Errorf("mark used challenge: %w", err)
		}
		return false, nil
	}
	used, err := l.IsJTIUsed(ctx, jti)
	if err != nil || used {
		return false, err
	}
	if err := l.counter.backend.Set(ctx, key, []byte("1"), challengeTokenTTL); err != nil {
		return false, fmt.Errorf("mark used challenge: %w", err)
	}
	return true, nil
}

var (
	_ LockoutChecker    = (*SharedLockout)(nil)
	_ MFALockoutChecker = (*SharedMFALockout)(nil)
	_ MFALockoutChecker = processMFALockout{}
)
