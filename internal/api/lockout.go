package api

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// DefaultMaxFailedAttempts is the default max failed login attempts
// per user within the lockout window before the account is locked out.
const DefaultMaxFailedAttempts = 5

// DefaultLockoutWindow is the default window for counting login failures.
const DefaultLockoutWindow = 15 * time.Minute

// maxTrackedLockouts is the size at which the password failure windows are
// first swept. A window is read again only when its user signs in, so an
// account that failed once and never came back would keep its entry for the
// life of the process.
const maxTrackedLockouts = 4096

// Reservation is one attempt a lockout counted before its answer was checked.
// It names the window the attempt was counted in, so releasing it gives back
// that attempt and never one counted in a later window.
type Reservation struct {
	// Count is the number of attempts in the window, this one included when
	// it was counted.
	Count  int
	window int64 // unix nanos the window opened
}

// lockoutUserState is one user's failure window.
//
// Both fields are read and written only under the owning InMemoryLockout's
// mutex. The entry's contents and its lifetime need the same lock: a release
// removes an entry from the map, so a reservation holding only a pointer to
// it could stamp its attempt onto a state nobody will read again.
type lockoutUserState struct {
	failures    atomic.Int64
	windowStart atomic.Int64 // unix nanos of the first failure in the current window
}

// InMemoryLockout is a process-local, per-user login failure tracker.
// It enforces a fixed-window limit: once the window holds the limit's
// attempts, ReserveAttempt refuses until the window closes.
//
// Unlike InMemoryMFALockout, this does not track per-challenge attempts
// (MFA is a separate concern). It only tracks password-login failures.
//
// Safe for concurrent use. Zero value is NOT usable: use NewInMemoryLockout.
type InMemoryLockout struct {
	maxAttempts int
	window      time.Duration
	now         func() time.Time

	mu      sync.Mutex
	entries map[uuid.UUID]*lockoutUserState
	sweepAt int // the size that triggers the next sweep of entries (see nextSweep)
	// flights is each key's count of checks in flight (see AddInFlight).
	// A key leaves it when its count reaches zero.
	flights map[uuid.UUID]int
}

// NewInMemoryLockout creates an in-memory lockout checker for password
// login brute-force protection. Zero-value config fields fall back to
// package defaults.
func NewInMemoryLockout(maxAttempts int, window time.Duration) *InMemoryLockout {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxFailedAttempts
	}
	if window <= 0 {
		window = DefaultLockoutWindow
	}
	return &InMemoryLockout{
		maxAttempts: maxAttempts,
		window:      window,
		now:         time.Now,
		entries:     make(map[uuid.UUID]*lockoutUserState),
		sweepAt:     maxTrackedLockouts,
		flights:     make(map[uuid.UUID]int),
	}
}

func (l *InMemoryLockout) getOrCreate(userID uuid.UUID) *lockoutUserState {
	s, ok := l.entries[userID]
	if !ok {
		if len(l.entries) >= l.sweepAt {
			now := l.now().UnixNano()
			for id, e := range l.entries {
				if now-e.windowStart.Load() > int64(l.window) {
					delete(l.entries, id)
				}
			}
			l.sweepAt = nextSweep(len(l.entries), maxTrackedLockouts)
		}
		s = &lockoutUserState{}
		l.entries[userID] = s
	}
	return s
}

// ReserveAttempt counts one password attempt against the user before the
// password is checked, unless the open window already holds limit attempts.
// It returns the reservation and whether the attempt was counted. If no
// active window exists (or the previous window expired), a new window starts
// now.
//
// The read and the increment are one step under l.mu, so of many concurrent
// attempts only limit are counted and only those reach the password check.
// Counting after the check instead lets every request that read the count
// before the first failure landed through.
func (l *InMemoryLockout) ReserveAttempt(ctx context.Context, userID uuid.UUID, limit int) (Reservation, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	s := l.getOrCreate(userID)
	now := l.now().UnixNano()

	// Start a fresh window if the previous one expired. A zero windowStart is
	// a state that has never recorded anything, which counts as expired.
	if now-s.windowStart.Load() > int64(l.window) {
		s.failures.Store(0)
		s.windowStart.Store(now)
	}

	r := Reservation{Count: int(s.failures.Load()), window: s.windowStart.Load()}
	if r.Count >= limit {
		return r, false, nil
	}
	r.Count = int(s.failures.Add(1))
	return r, true, nil
}

// ReleaseAttempt gives back one attempt reserved in the user's current
// window. A window that has expired or been replaced is left as it is, and a
// window whose count reaches zero is removed from the map.
func (l *InMemoryLockout) ReleaseAttempt(ctx context.Context, userID uuid.UUID, r Reservation) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	s, ok := l.entries[userID]
	if !ok || s.windowStart.Load() != r.window || l.now().UnixNano()-r.window > int64(l.window) {
		return nil
	}
	if s.failures.Load() <= 1 {
		delete(l.entries, userID)
		return nil
	}
	s.failures.Add(-1)
	return nil
}

// AddInFlight moves the key's count of checks in flight by delta, never
// below zero, and returns the count after the move. A delta of zero reads it.
func (l *InMemoryLockout) AddInFlight(_ context.Context, key uuid.UUID, delta int) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := max(l.flights[key]+delta, 0)
	if n == 0 {
		delete(l.flights, key)
	} else {
		l.flights[key] = n
	}
	return n, nil
}

// credentialAttemptKey names the counter of the account's current password.
// It is a name-based UUID of the account and its stored hash, so a new
// password, from a reset or a change, starts counters of its own. Every
// sign-in reads the account row, so this holds on every replica and in the
// shared backend with nothing sent between them, and the windows spent on
// the old password expire on their own.
func credentialAttemptKey(u *domain.User) uuid.UUID {
	return uuid.NewSHA1(u.ID, []byte(u.PasswordHash))
}

// networkAttemptKey names the counter of one account's password attempts
// from one network. It is a name-based UUID in the account's namespace, so
// the lockouts keep it in the same shape and keyspace as the account's own
// counter without colliding with it.
func networkAttemptKey(userID uuid.UUID, network string) uuid.UUID {
	return uuid.NewSHA1(userID, []byte(network))
}

// stepUpAttemptKey names the counter of one account's password step-ups. It
// lives in the account's namespace beside the network counters, and no
// network is spelled "step-up", so it collides with none of them.
func stepUpAttemptKey(userID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(userID, []byte("step-up"))
}
