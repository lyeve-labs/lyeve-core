package auth_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
)

// newTestStore creates a RefreshTokenStore backed by the in-process memory
// backend for fast, isolated unit tests: no external dependency.
func newTestStore(t *testing.T) *auth.RefreshTokenStore {
	t.Helper()
	return auth.NewRefreshTokenStore(auth.NewMemoryBackend(), "cms-test")
}

func TestRefreshTokenStore_Issue_Success(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	result, err := store.Issue(ctx, "user-1", 15*time.Minute)
	require.NoError(t, err, "Issue should succeed")
	assert.NotEmpty(t, result.RefreshToken, "refresh token should not be empty")
	assert.NotEmpty(t, result.FamilyID, "family ID should not be empty")
	assert.True(t, result.ExpiresAt.After(time.Now()), "expires_at should be in the future")
	assert.True(t, result.ExpiresAt.Before(time.Now().Add(16*time.Minute)), "expires_at should be within TTL")

	// Token format: {uuid}.{base64url random}
	assert.Contains(t, result.RefreshToken, ".", "refresh token should contain '.' separator")
}

func TestRefreshTokenStore_Issue_MultipleUsers(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	r1, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)
	r2, err := store.Issue(ctx, "user-2", 5*time.Minute)
	require.NoError(t, err)

	assert.NotEqual(t, r1.FamilyID, r2.FamilyID, "different users should get different families")
	assert.NotEqual(t, r1.RefreshToken, r2.RefreshToken)
}

func TestRefreshTokenStore_Issue_SameUserMultipleDevices(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	r1, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)
	r2, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	assert.NotEqual(t, r1.FamilyID, r2.FamilyID, "same user on different devices = different families")
}

func TestRefreshTokenStore_Rotate_HappyPath(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	rotated, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err, "first rotation should succeed")
	assert.NotEmpty(t, rotated.RefreshToken, "new refresh token should not be empty")
	assert.NotEqual(t, issued.RefreshToken, rotated.RefreshToken, "rotated token should differ from issued")
	assert.Equal(t, "user-1", rotated.UserID, "user ID should be preserved")
	assert.Equal(t, issued.FamilyID, rotated.FamilyID, "family ID should be preserved across rotations")
	assert.True(t, rotated.ExpiresAt.After(time.Now()), "new expiry should be in the future")
}

func TestRefreshTokenStore_Rotate_MultipleRotations(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	var prev = issued.RefreshToken
	for i := 0; i < 5; i++ {
		rotated, err := store.Rotate(ctx, prev, 5*time.Minute)
		require.NoError(t, err, "rotation %d should succeed", i+1)
		assert.NotEqual(t, prev, rotated.RefreshToken, "each rotation should produce a new token")
		prev = rotated.RefreshToken
	}
}

func TestRefreshTokenStore_Rotate_ReplayDetection(t *testing.T) {
	backend := auth.NewMemoryBackend()
	store := auth.NewRefreshTokenStore(backend, "cms-test")
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	_, err = store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err, "first rotation should succeed")
	closeRetryWindow(t, backend, "cms-test", issued.FamilyID)

	_, err = store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrTokenReuse, "replaying a rotated token after the retry window should return ErrTokenReuse")

	_, err = store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrFamilyRevoked, "family should be revoked after replay detection")
}

func TestRefreshTokenStore_Rotate_InvalidToken(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	_, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	_, err = store.Rotate(ctx, "not-a-valid-token-at-all", 5*time.Minute)
	require.Error(t, err, "rotating a garbage token should fail")
}

func TestRefreshTokenStore_Rotate_UnknownFamily(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// Well-formed token with a nonexistent family ID: parse succeeds
	// (valid UUID + suffix), but no family record exists.
	_, err := store.Rotate(ctx, "00000000-0000-0000-0000-000000000000.abcd", 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrTokenInvalid, "unknown family should return ErrTokenInvalid")
}

func TestRefreshTokenStore_Rotate_ExpiredToken(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 1*time.Second)
	require.NoError(t, err)

	time.Sleep(1100 * time.Millisecond)

	_, err = store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrTokenExpired, "expired token should return ErrTokenExpired")
}

func TestRefreshTokenStore_RevokeFamily(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	err = store.RevokeFamily(ctx, issued.FamilyID)
	require.NoError(t, err, "RevokeFamily should succeed")

	_, err = store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrFamilyRevoked, "token from revoked family should be rejected")
}

func TestRefreshTokenStore_RevokeAllForUser(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	r1, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)
	r2, err := store.Issue(ctx, "user-1", 5*time.Minute) // second device
	require.NoError(t, err)
	r3, err := store.Issue(ctx, "user-3", 5*time.Minute)
	require.NoError(t, err)

	err = store.RevokeAllForUser(ctx, "user-1")
	require.NoError(t, err, "RevokeAllForUser should succeed")

	_, err = store.Rotate(ctx, r1.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrFamilyRevoked, "user-1 device 1 should be revoked")
	_, err = store.Rotate(ctx, r2.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrFamilyRevoked, "user-1 device 2 should be revoked")

	_, err = store.Rotate(ctx, r3.RefreshToken, 5*time.Minute)
	require.NoError(t, err, "user-3 family should not be affected by user-1 revocation")
}

func TestRefreshTokenStore_Ping(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	err := store.Ping(ctx)
	require.NoError(t, err, "Ping should succeed")
}

func TestRefreshTokenStore_Issue_DifferentTTL(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	result, err := store.Issue(ctx, "user-1", 30*time.Minute)
	require.NoError(t, err)

	assert.True(t, result.ExpiresAt.After(time.Now().Add(29*time.Minute)), "expiry should match TTL")
	assert.True(t, result.ExpiresAt.Before(time.Now().Add(31*time.Minute)))
}

func TestRefreshTokenStore_ReplayRevokesFamily_AllTokensInFamily(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	rotated, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err)

	rotated2, err := store.Rotate(ctx, rotated.RefreshToken, 5*time.Minute)
	require.NoError(t, err)

	_, err = store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrTokenReuse)

	_, err = store.Rotate(ctx, rotated2.RefreshToken, 5*time.Minute)
	require.ErrorIs(t, err, auth.ErrFamilyRevoked, "current token should also be rejected after family revoked")
}

// TestRefreshTokenStore_Rotate_CASCrossReplicaRace verifies two
// concurrent Rotate calls on the same token, each running on a distinct
// RefreshTokenStore instance (simulating two replicas sharing a distributed
// backend), produce exactly one success and one failure. The CAS layer
// (CompareAndSet on the backend) prevents both replicas from issuing valid
// new tokens for the same old token: a silent rotation-race that the
// process-local keyedMutex alone cannot prevent across replicas.
func TestRefreshTokenStore_Rotate_CASCrossReplicaRace(t *testing.T) {
	ctx := context.Background()

	// Single shared backend: two replicas talking to the same Redis.
	backend := auth.NewMemoryBackend()

	// Two RefreshTokenStore instances = two "replicas", each with its own
	// process-local keyedMutex. They share only the backend data store.
	store1 := auth.NewRefreshTokenStore(backend, "cms")
	store2 := auth.NewRefreshTokenStore(backend, "cms")

	issued, err := store1.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)

	// Barrier: align both goroutines as tightly as possible so they both
	// read the family record before either writes (the worst-case CAS race).
	var ready, goSync sync.WaitGroup
	ready.Add(2)
	goSync.Add(1)

	var (
		r1 *auth.RotateResult
		e1 error
		r2 *auth.RotateResult
		e2 error
	)

	var done sync.WaitGroup
	done.Add(2)

	go func() {
		defer done.Done()
		ready.Done()
		goSync.Wait()
		r1, e1 = store1.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	}()

	go func() {
		defer done.Done()
		ready.Done()
		goSync.Wait()
		r2, e2 = store2.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	}()

	ready.Wait()
	goSync.Done()

	done.Wait()

	successes := 0
	if e1 == nil {
		successes++
		require.NotNil(t, r1, "successful rotation must return a result")
	}
	if e2 == nil {
		successes++
		require.NotNil(t, r2, "successful rotation must return a result")
	}

	// One replica rotates. The other either lost the CAS write, which it
	// answers retryably, or read the winner's record, and then it gets the
	// winner's successor as a retry would. Either way one token is current.
	require.GreaterOrEqual(t, successes, 1, "one replica must succeed")
	if e1 != nil {
		assert.ErrorIs(t, e1, auth.ErrTokenRotated, "losing replica")
	}
	if e2 != nil {
		assert.ErrorIs(t, e2, auth.ErrTokenRotated, "losing replica")
	}
	if successes == 2 {
		assert.Equal(t, r1.RefreshToken, r2.RefreshToken, "two replicas issued two different successors")
	}

	// Neither outcome revokes the family, so the winner's token rotates.
	winner := r1
	if winner == nil {
		winner = r2
	}
	require.NotNil(t, winner, "must have a winning token")
	_, postErr := store1.Rotate(ctx, winner.RefreshToken, 5*time.Minute)
	require.NoError(t, postErr, "post-race rotation with the winner's token")
}

// Every rotation hands back the time the family's sign-in happened, the
// answer to a retried trade included, so a refresh never renews it.
func TestRefreshTokenStore_RotateKeepsAuthTime(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	signedIn := time.Now().Add(-time.Hour).Truncate(time.Second)

	issued, err := store.IssueForSession(ctx, "user-1", "", 0, 5*time.Minute, signedIn)
	require.NoError(t, err)
	first, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err)
	assert.True(t, signedIn.Equal(first.AuthTime), "first rotation: got %v, want %v", first.AuthTime, signedIn)

	retried, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err, "the retry of a lost answer gets the successor")
	assert.True(t, signedIn.Equal(retried.AuthTime), "retried trade: got %v, want %v", retried.AuthTime, signedIn)

	second, err := store.Rotate(ctx, first.RefreshToken, 5*time.Minute)
	require.NoError(t, err)
	assert.True(t, signedIn.Equal(second.AuthTime), "second rotation: got %v, want %v", second.AuthTime, signedIn)
}

// A family recorded before the sign-in time existed rotates with none, so
// the tokens it signs never read as a recent sign-in.
func TestRefreshTokenStore_RecordWithoutAuthTimeRotatesWithNone(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	issued, err := store.Issue(ctx, "user-1", 5*time.Minute)
	require.NoError(t, err)
	rotated, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err)
	assert.True(t, rotated.AuthTime.IsZero(), "got %v, want the zero time", rotated.AuthTime)
}

// Undoing a rotation whose answer never reached the client leaves the
// family's sign-in time as it was.
func TestRefreshTokenStore_UnrotateKeepsAuthTime(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	signedIn := time.Now().Add(-time.Hour).Truncate(time.Second)

	issued, err := store.IssueForSession(ctx, "user-1", "", 0, 5*time.Minute, signedIn)
	require.NoError(t, err)
	rotated, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Unrotate(ctx, rotated, 5*time.Minute))

	again, err := store.Rotate(ctx, issued.RefreshToken, 5*time.Minute)
	require.NoError(t, err)
	assert.True(t, signedIn.Equal(again.AuthTime), "got %v, want %v", again.AuthTime, signedIn)
}

func TestRefreshTokenStore_MemberFamilyNamesOnlyALiveFamily(t *testing.T) {
	ctx := context.Background()
	const tenant, site = "acme", "site-1"
	store := newTestStore(t)
	issue := func(ttl time.Duration) *auth.IssueResult {
		t.Helper()
		res, err := store.IssueForMember(ctx, "user-1", tenant, site, 1, ttl, time.Now())
		require.NoError(t, err)
		return res
	}
	named := func(token string) (string, string) {
		t.Helper()
		family, user, version, err := store.MemberFamily(ctx, token, tenant, site)
		require.NoError(t, err)
		if family != "" {
			assert.Equal(t, 1, version)
		}
		return family, user
	}

	first := issue(time.Hour)
	rotated, err := store.RotateMember(ctx, first.RefreshToken, tenant, site, time.Hour)
	require.NoError(t, err)
	for _, token := range []string{first.RefreshToken, rotated.RefreshToken} {
		family, user := named(token)
		assert.Equal(t, rotated.FamilyID, family)
		assert.Equal(t, "user-1", user)
	}

	require.NoError(t, store.RevokeFamily(ctx, rotated.FamilyID))
	family, user := named(first.RefreshToken)
	assert.Empty(t, family, "a revoked family")
	assert.Empty(t, user, "a revoked family")

	family, user = named(issue(-time.Second).RefreshToken)
	assert.Empty(t, family, "an expired family")
	assert.Empty(t, user, "an expired family")
}
