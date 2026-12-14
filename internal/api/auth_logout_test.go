package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// Logout revokes the refresh family only when the caller presents a token of
// that family that the store holds and the family is the caller's own. A
// family id is enough to name a family, so revoking on the id alone let any
// signed-in user end another person's session.
func TestLogout_RevokesOnlyTheCallersOwnFamily(t *testing.T) {
	victim := newRefreshFixture(t)
	familyID, _, err := auth.RefreshTokenFamilyID(victim.token)
	require.NoError(t, err)

	otherOwner := uuid.NewString()
	other, err := victim.store.IssueForSession(context.Background(), otherOwner, "", 0, 15*time.Minute, time.Time{})
	require.NoError(t, err)

	logout := func(userID, refreshToken string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"refresh_token": refreshToken})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/admin/auth/logout", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		claims := makeClaims(uuid.MustParse(userID), "caller@test.com", []string{"editor"})
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		rr := httptest.NewRecorder()
		victim.h.Logout(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
	ownerOf := func(token string) string {
		t.Helper()
		res, err := victim.store.Rotate(context.Background(), token, 15*time.Minute)
		require.NoError(t, err, "the family must still be live")
		return res.UserID
	}

	// Another user names the victim's family with a token the store never issued.
	logout(uuid.NewString(), familyID+".forged")
	victimUser := ownerOf(victim.token)

	// Another user presents a real token of a family that is not theirs.
	stranger, err := victim.store.IssueForSession(context.Background(), victimUser, "", 0, 15*time.Minute, time.Time{})
	require.NoError(t, err)
	logout(uuid.NewString(), stranger.RefreshToken)
	assert.Equal(t, victimUser, ownerOf(stranger.RefreshToken))

	// The owner presenting their own token ends that family.
	logout(otherOwner, other.RefreshToken)
	_, err = victim.store.Rotate(context.Background(), other.RefreshToken, 15*time.Minute)
	assert.Error(t, err, "the family of a token whose owner logged out must be revoked")
}

// refusingWrites is a refresh token backend that stops taking writes once
// refuse is set, the way a cache that lost its primary still answers reads.
type refusingWrites struct {
	core.CacheBackend
	refuse atomic.Bool
}

func (b *refusingWrites) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if b.refuse.Load() {
		return errors.New("refresh backend refused the write")
	}
	return b.CacheBackend.Set(ctx, key, value, ttl)
}

// A logout that could not revoke the refresh family or invalidate the access
// tokens has not ended the session. Answering "logged out" tells the client
// there is nothing to retry while both tokens keep working, so the handler
// answers 503 and still clears the cookies.
func TestLogout_AnswersUnavailableWhenARevocationFails(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	dialects := map[string]func(*testing.T) db.DB{
		"postgres": testdb.Postgres,
		"mysql":    testdb.MySQL,
		"mssql":    testdb.MSSQL,
	}
	for name, open := range dialects {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("%s not selected", name)
			}
			ctx := context.Background()
			pool := open(t)
			users := db.NewUserStore(pool)
			user, err := users.Create(ctx, "logout@test.com", "x", []string{"editor"}, "default")
			require.NoError(t, err)

			backend := &refusingWrites{CacheBackend: auth.NewMemoryBackend()}
			store := auth.NewRefreshTokenStore(backend, "cms-test")
			h := NewAuthHandler(users, nil, pool, "test-secret-at-least-32-bytes-long!!", 3600, false)
			h.WithRefreshTokenStore(store, 15*time.Minute)

			issue := func(t *testing.T) string {
				t.Helper()
				issued, err := store.IssueForSession(ctx, user.ID.String(), "", 0, 15*time.Minute, time.Time{})
				require.NoError(t, err)
				return issued.RefreshToken
			}
			logout := func(t *testing.T, refreshToken string) *httptest.ResponseRecorder {
				t.Helper()
				body, err := json.Marshal(map[string]string{"refresh_token": refreshToken})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/api/admin/auth/logout", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				claims := makeClaims(user.ID, user.Email, user.Roles)
				req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
				rr := httptest.NewRecorder()
				h.Logout(rr, req)
				return rr
			}
			assertRefused := func(t *testing.T, rr *httptest.ResponseRecorder, cause string) {
				t.Helper()
				assert.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
				assert.NotContains(t, rr.Body.String(), "logged out")
				assert.NotContains(t, rr.Body.String(), cause, "the cause stays out of the response")
				cleared := false
				for _, c := range rr.Result().Cookies() {
					if c.Name == security.SessionCookieNameInsecure && c.MaxAge < 0 {
						cleared = true
					}
				}
				assert.True(t, cleared, "the session cookie is cleared either way")
			}

			require.Equal(t, http.StatusOK, logout(t, issue(t)).Code, "a logout whose writes succeed ends the session")

			t.Run("refresh family revocation fails", func(t *testing.T) {
				token := issue(t)
				backend.refuse.Store(true)
				defer backend.refuse.Store(false)
				assertRefused(t, logout(t, token), "refused the write")
			})

			t.Run("token version bump fails", func(t *testing.T) {
				token := issue(t)
				require.NoError(t, pool.Close())
				assertRefused(t, logout(t, token), "database is closed")
			})
		})
	}
}
