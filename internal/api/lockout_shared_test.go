package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

const lockoutTestSecret = "test-secret-at-least-32-bytes-long!!"

// replicaPair builds two auth handlers standing in for two replicas. With a
// backend they share it. Without one each keeps its own in-process lockouts.
func replicaPair(users userStore, mfa security.MFAStore, backend core.CacheBackend) (*AuthHandler, *AuthHandler) {
	h1 := NewAuthHandler(users, mfa, nil, lockoutTestSecret, 3600, false)
	h2 := NewAuthHandler(users, mfa, nil, lockoutTestSecret, 3600, false)
	h1.WithSharedLockoutBackend(backend)
	h2.WithSharedLockoutBackend(backend)
	return h1, h2
}

func oneUser(t *testing.T) (*fakeUserStore, uuid.UUID) {
	t.Helper()
	uid := uuid.New()
	hash, err := auth.HashPassword("bcrypt", "correct-horse-battery-staple")
	require.NoError(t, err)
	return &fakeUserStore{byEmail: map[string]*domain.User{
		"user@test.com": {ID: uid, Email: "user@test.com", PasswordHash: hash},
	}}, uid
}

// accountCounter is the key of the account-wide counter of oneUser's
// account, which belongs to its current password.
func accountCounter(users *fakeUserStore) uuid.UUID {
	users.mu.RLock()
	defer users.mu.RUnlock()
	return credentialAttemptKey(users.byEmail["user@test.com"])
}

func failLogin(t *testing.T, h *AuthHandler) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/auth/login",
		strings.NewReader(makeLoginBody("user@test.com", "wrong-password")))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.Login(rr, req)
	require.Equal(t, http.StatusUnauthorized, rr.Code)
}

// splitFailuresLocks spends the attempt limit across two replicas, three
// wrong passwords on one and the rest on the other, and reports whether the
// second replica then counts the user as locked.
func splitFailuresLocks(t *testing.T, h1, h2 *AuthHandler, uid uuid.UUID) bool {
	t.Helper()
	for i := 0; i < 3; i++ {
		failLogin(t, h1)
	}
	for i := 3; i < h2.MaxFailedAttempts; i++ {
		failLogin(t, h2)
	}
	n, err := lockoutCount(h2.lockoutChecker, uid)
	require.NoError(t, err)
	return n >= h2.MaxFailedAttempts
}

func TestSharedLockout_TwoReplicasEnforceOneLimit(t *testing.T) {
	t.Parallel()
	users, _ := oneUser(t)
	h1, h2 := replicaPair(users, nil, auth.NewFlushProtectedBackend(auth.NewMemoryBackend()))

	assert.True(t, splitFailuresLocks(t, h1, h2, accountCounter(users)),
		"failures on two replicas sharing a backend must add up to one limit")
}

// The negative control: the same sequence against the in-process lockouts
// leaves the account open, which is the defect the shared backend removes.
func TestInMemoryLockout_TwoReplicasCountSeparately(t *testing.T) {
	t.Parallel()
	users, _ := oneUser(t)
	h1, h2 := replicaPair(users, nil, nil)

	assert.False(t, splitFailuresLocks(t, h1, h2, accountCounter(users)),
		"in-process lockouts count per replica, so the split sequence must not lock")
}

func TestSharedLockout_RestartKeepsLockout(t *testing.T) {
	t.Parallel()
	users, _ := oneUser(t)
	backend := auth.NewFlushProtectedBackend(auth.NewMemoryBackend())
	before, _ := replicaPair(users, nil, backend)
	for i := 0; i < before.MaxFailedAttempts; i++ {
		failLogin(t, before)
	}

	after := NewAuthHandler(users, nil, nil, lockoutTestSecret, 3600, false)
	after.WithSharedLockoutBackend(backend)
	n, err := lockoutCount(after.lockoutChecker, accountCounter(users))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, after.MaxFailedAttempts, "a new process on the same backend must still see the lockout")
}

// noLimit is a limit no test reaches, for the tests about counting rather
// than refusing.
const noLimit = 1 << 30

func reserveErr(_ Reservation, _ bool, err error) error { return err }

// Of many concurrent reservations on two replicas, exactly the limit are
// counted and the rest are refused without writing.
func TestSharedLockout_ConcurrentReservesStopAtTheLimit(t *testing.T) {
	t.Parallel()
	backend := auth.NewFlushProtectedBackend(auth.NewMemoryBackend())
	a := NewSharedLockout(backend, time.Hour)
	b := NewSharedLockout(backend, time.Hour)
	uid := uuid.New()

	const callers, limit = 12, 5
	var wg sync.WaitGroup
	var granted atomic.Int32
	for i := 0; i < callers; i++ {
		l := a
		if i%2 == 1 {
			l = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := l.ReserveAttempt(context.Background(), uid, limit)
			assert.NoError(t, err)
			if ok {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(limit), granted.Load())
	n, err := lockoutCount(a, uid)
	require.NoError(t, err)
	assert.Equal(t, limit, n)
}

// A release gives back one attempt and leaves the rest of the window counted.
func TestSharedLockout_ReleaseGivesBackOneAttempt(t *testing.T) {
	t.Parallel()
	l := NewSharedLockout(auth.NewMemoryBackend(), time.Hour)
	uid := uuid.New()
	first, ok, err := l.ReserveAttempt(context.Background(), uid, 5)
	require.NoError(t, err)
	require.True(t, ok)
	for i := 1; i < 5; i++ {
		require.NoError(t, reserveErr(l.ReserveAttempt(context.Background(), uid, 5)))
	}
	_, ok, err = l.ReserveAttempt(context.Background(), uid, 5)
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, l.ReleaseAttempt(context.Background(), uid, first))
	r, ok, err := l.ReserveAttempt(context.Background(), uid, 5)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, 5, r.Count)
	_, ok, err = l.ReserveAttempt(context.Background(), uid, 5)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestSharedLockout_ConcurrentReplicasCountEveryFailure(t *testing.T) {
	t.Parallel()
	backend := auth.NewFlushProtectedBackend(auth.NewMemoryBackend())
	a := NewSharedLockout(backend, time.Hour)
	b := NewSharedLockout(backend, time.Hour)
	uid := uuid.New()

	// Each lost compare-and-set means another writer won, so with fewer
	// writers than the retry bound every one of them lands.
	const writers = 12
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		l := a
		if i%2 == 1 {
			l = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- reserveErr(l.ReserveAttempt(context.Background(), uid, noLimit))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	n, err := lockoutCount(a, uid)
	require.NoError(t, err)
	assert.Equal(t, writers, n)
}

// racingBackend lets another replica write the counter between this
// replica's read and its compare-and-set, once.
type racingBackend struct {
	*auth.MemoryBackend
	once sync.Once
	race func()
	casN atomic.Int32
}

func (r *racingBackend) CompareAndSet(ctx context.Context, key string, oldVal, newVal []byte, ttl time.Duration) error {
	r.casN.Add(1)
	r.once.Do(r.race)
	return r.MemoryBackend.CompareAndSet(ctx, key, oldVal, newVal, ttl)
}

func TestSharedLockout_CASContentionCountsBothFailures(t *testing.T) {
	t.Parallel()
	mem := auth.NewMemoryBackend()
	other := NewSharedLockout(mem, time.Hour)
	uid := uuid.New()
	rb := &racingBackend{MemoryBackend: mem}
	rb.race = func() { require.NoError(t, reserveErr(other.ReserveAttempt(context.Background(), uid, noLimit))) }
	l := NewSharedLockout(rb, time.Hour)

	require.NoError(t, reserveErr(l.ReserveAttempt(context.Background(), uid, noLimit)))

	n, err := lockoutCount(l, uid)
	require.NoError(t, err)
	assert.Equal(t, 2, n, "the failure that lost the race must be retried, not dropped")
	assert.Equal(t, int32(2), rb.casN.Load(), "one lost compare-and-set, one retry")
}

// setOnlyBackend has no compare-and-set, so the counter uses Get then Set.
type setOnlyBackend struct{ mem *auth.MemoryBackend }

func (b setOnlyBackend) Get(ctx context.Context, k string) ([]byte, error) { return b.mem.Get(ctx, k) }
func (b setOnlyBackend) Set(ctx context.Context, k string, v []byte, ttl time.Duration) error {
	return b.mem.Set(ctx, k, v, ttl)
}
func (b setOnlyBackend) Delete(ctx context.Context, k string) error { return b.mem.Delete(ctx, k) }
func (b setOnlyBackend) Flush(ctx context.Context) error            { return b.mem.Flush(ctx) }

func TestSharedLockout_BackendWithoutCASStillCounts(t *testing.T) {
	t.Parallel()
	l := NewSharedLockout(setOnlyBackend{mem: auth.NewMemoryBackend()}, time.Hour)
	uid := uuid.New()
	for i := 0; i < 3; i++ {
		require.NoError(t, reserveErr(l.ReserveAttempt(context.Background(), uid, noLimit)))
	}
	n, err := lockoutCount(l, uid)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
}

// downBackend is a cache backend whose server cannot be reached.
type downBackend struct{}

var errBackendDown = errors.New("dial tcp: connection refused")

func (downBackend) Get(context.Context, string) ([]byte, error)              { return nil, errBackendDown }
func (downBackend) Set(context.Context, string, []byte, time.Duration) error { return errBackendDown }
func (downBackend) Delete(context.Context, string) error                     { return errBackendDown }
func (downBackend) Flush(context.Context) error                              { return errBackendDown }
func (downBackend) Ping(context.Context) error                               { return errBackendDown }
func (downBackend) CompareAndSet(context.Context, string, []byte, []byte, time.Duration) error {
	return errBackendDown
}

func TestSharedLockout_UnreachableBackendIsAnError(t *testing.T) {
	t.Parallel()
	l := NewSharedLockout(downBackend{}, time.Hour)
	require.Error(t, reserveErr(l.ReserveAttempt(context.Background(), uuid.New(), noLimit)),
		"an outage must not read as an empty window")
}

func mfaVerify(h *AuthHandler, challengeToken, code string) int {
	req := httptest.NewRequest(http.MethodPost, "/api/admin/auth/mfa-verify",
		strings.NewReader(makeMFAVerifyBody(challengeToken, code)))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.MFAVerify(rr, req)
	return rr.Code
}

func mfaFixture(t *testing.T) (security.MFAStore, string) {
	t.Helper()
	totpSecret := "JBSWY3DPEHPK3PXP"
	enc, err := security.EncryptSecret(totpSecret, lockoutTestSecret)
	require.NoError(t, err)
	return &fakeMFAStoreWithEncryptedSecret{encSecret: enc}, totpSecret
}

func TestSharedMFALockout_ChallengeUsedOnOneReplicaRefusedOnAnother(t *testing.T) {
	t.Parallel()
	mfa, totpSecret := mfaFixture(t)
	uid := uuid.New()
	h1, h2 := replicaPair(oneAccount(uid, "test@example.com", "admin"), mfa, auth.NewFlushProtectedBackend(auth.NewMemoryBackend()))

	code, err := totp.GenerateCode(totpSecret, time.Now())
	require.NoError(t, err)
	challenge, err := auth.SignChallenge(lockoutTestSecret, uid, "test@example.com", []string{"admin"}, "")
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, mfaVerify(h1, challenge, code))
	assert.Equal(t, http.StatusUnauthorized, mfaVerify(h2, challenge, code),
		"a challenge consumed on one replica must be refused on the other")
}

func TestSharedMFALockout_JTIMarkedOnOneSeenOnAnother(t *testing.T) {
	t.Parallel()
	backend := auth.NewFlushProtectedBackend(auth.NewMemoryBackend())
	a := NewSharedMFALockout(backend, 0, 0)
	b := NewSharedMFALockout(backend, 0, 0)
	ctx := context.Background()

	used, err := b.IsJTIUsed(ctx, "jti-1")
	require.NoError(t, err)
	require.False(t, used)

	won, err := a.MarkJTIUsed(ctx, "jti-1")
	require.NoError(t, err)
	require.True(t, won)
	used, err = b.IsJTIUsed(ctx, "jti-1")
	require.NoError(t, err)
	assert.True(t, used)
	won, err = b.MarkJTIUsed(ctx, "jti-1")
	require.NoError(t, err)
	assert.False(t, won, "a challenge spent on one replica cannot be spent again on another")
}

func TestSharedMFALockout_FailuresOnTwoReplicasLockTheUser(t *testing.T) {
	t.Parallel()
	mfa, _ := mfaFixture(t)
	h1, h2 := replicaPair(nil, mfa, auth.NewFlushProtectedBackend(auth.NewMemoryBackend()))
	uid := uuid.New()

	// A fresh challenge per attempt, so only the per-user cap can trip.
	for i := 0; i < DefaultMFAVerifyMaxAttempts; i++ {
		h := h1
		if i >= 3 {
			h = h2
		}
		challenge, err := auth.SignChallenge(lockoutTestSecret, uid, "test@example.com", []string{"admin"}, "")
		require.NoError(t, err)
		require.Equal(t, http.StatusUnprocessableEntity, mfaVerify(h, challenge, "000000"), "attempt %d", i+1)
	}

	challenge, err := auth.SignChallenge(lockoutTestSecret, uid, "test@example.com", []string{"admin"}, "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusTooManyRequests, mfaVerify(h1, challenge, "000000"))
}

func TestSharedMFALockout_ChallengeAttemptsShared(t *testing.T) {
	t.Parallel()
	backend := auth.NewMemoryBackend()
	a := NewSharedMFALockout(backend, 0, 0)
	b := NewSharedMFALockout(backend, 0, 0)
	ctx := context.Background()
	for i := 0; i < DefaultMFAChallengeMaxAttempts; i++ {
		l := a
		if i%2 == 1 {
			l = b
		}
		spent, err := l.ReserveChallengeAttempt(ctx, "hash")
		require.NoError(t, err)
		require.True(t, spent, "attempt %d", i+1)
	}
	spent, err := a.ReserveChallengeAttempt(ctx, "hash")
	require.NoError(t, err)
	assert.False(t, spent, "the challenge's attempts are spent across both replicas")
}

func TestSharedMFALockout_UnreachableBackendRefusesChallenge(t *testing.T) {
	t.Parallel()
	mfa, totpSecret := mfaFixture(t)
	h := NewAuthHandler(nil, mfa, nil, lockoutTestSecret, 3600, false)
	h.WithSharedLockoutBackend(downBackend{})

	used, err := h.mfaLockoutChecker.IsJTIUsed(context.Background(), "any")
	require.Error(t, err)
	assert.True(t, used, "an unreadable replay state must read as used")

	code, err := totp.GenerateCode(totpSecret, time.Now())
	require.NoError(t, err)
	challenge, err := auth.SignChallenge(lockoutTestSecret, uuid.New(), "test@example.com", []string{"admin"}, "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, mfaVerify(h, challenge, code),
		"a valid code must not get through while the replay guard is down")
}

func TestAuthHandler_WithSharedLockoutBackendNilKeepsInProcess(t *testing.T) {
	t.Parallel()
	h := NewAuthHandler(nil, nil, nil, lockoutTestSecret, 3600, false)
	h.WithSharedLockoutBackend(nil)

	_, ok := h.lockoutChecker.(*InMemoryLockout)
	assert.True(t, ok)
	_, ok = h.mfaLockoutChecker.(processMFALockout)
	assert.True(t, ok)
}

// The shared count of checks in flight expires a fixed time after the move
// that created it. Later moves keep that expiry, so a count a check left
// behind cannot be kept alive by the attempts that follow it, and a move
// down from a request that has ended still lands.
func TestSharedLockout_InFlightCountKeepsItsFirstExpiry(t *testing.T) {
	backend := auth.NewMemoryBackend()
	l := NewSharedLockout(backend, 0)
	key := uuid.New()
	stored := func() windowState {
		raw, err := backend.Get(context.Background(), sharedLockoutKeyspace+"flight:"+key.String())
		require.NoError(t, err)
		st, ok := decodeWindowState(raw)
		require.True(t, ok, "stored value %q", raw)
		return st
	}

	n, err := l.AddInFlight(context.Background(), key, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	first := stored()
	assert.InDelta(t, time.Now().Add(flightTTL).UnixNano(), first.start, float64(time.Second))

	time.Sleep(2 * time.Millisecond)
	_, err = l.AddInFlight(context.Background(), key, 1)
	require.NoError(t, err)
	assert.Equal(t, first.start, stored().start, "a later move changed the expiry")

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	h := &AuthHandler{}
	n, ok := h.moveInFlight(ended, l, uuid.New(), key, -1)
	assert.True(t, ok)
	assert.Equal(t, 1, n)
	assert.Equal(t, windowState{count: 1, start: first.start}, stored())
}

// losingCASBackend is the in-memory backend whose next lose compare-and-sets
// fail as lost races.
type losingCASBackend struct {
	*auth.MemoryBackend
	lose atomic.Int64
}

func (b *losingCASBackend) CompareAndSet(ctx context.Context, key string, oldVal, newVal []byte, ttl time.Duration) error {
	if b.lose.Add(-1) >= 0 {
		return auth.ErrCASFailed
	}
	return b.MemoryBackend.CompareAndSet(ctx, key, oldVal, newVal, ttl)
}

// A check leaves flight even when its move loses more compare-and-sets than
// a move into flight may retry, because a lost move out would hold the count
// up for every step-up until it expires. A move out that never wins ends with
// its timeout instead of retrying for good.
func TestSharedLockout_MoveOutOfFlightRetriesUntilItsTimeout(t *testing.T) {
	ctx := context.Background()
	backend := &losingCASBackend{MemoryBackend: auth.NewMemoryBackend()}
	l := NewSharedLockout(backend, 0)
	h := &AuthHandler{}
	key := uuid.New()

	_, err := l.AddInFlight(ctx, key, 1)
	require.NoError(t, err)
	backend.lose.Store(2 * maxCounterCASAttempts)
	n, ok := h.moveInFlight(ctx, l, uuid.New(), key, -1)
	require.True(t, ok, "a move out of flight gave up after losing %d compare-and-sets", 2*maxCounterCASAttempts)
	assert.Equal(t, 0, n)

	_, err = l.AddInFlight(ctx, key, 1)
	require.NoError(t, err)
	backend.lose.Store(1 << 62)
	done := make(chan bool, 1)
	go func() {
		_, ok := h.moveInFlight(ctx, l, uuid.New(), key, -1)
		done <- ok
	}()
	select {
	case ok := <-done:
		assert.False(t, ok, "a move out of flight won a compare-and-set that always loses")
	case <-time.After(2 * flightSettleTimeout):
		t.Fatalf("a move out of flight that never wins was still retrying after %s", 2*flightSettleTimeout)
	}
}
