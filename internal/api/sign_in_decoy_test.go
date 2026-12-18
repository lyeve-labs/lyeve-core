package api

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// bytesAllocated returns the heap bytes serve allocated. An argon2id compare
// allocates its whole memory parameter, tens of MiB, where a bcrypt compare
// allocates a few KiB. The figure tells which algorithm a sign-in ran without
// reading a clock, which a loaded runner skews. Not for parallel tests: the
// counter is the process's.
func bytesAllocated(serve func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	serve()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// With argon2id configured, a known account's wrong password costs one
// argon2id compare. Every sign-in that never reaches a stored hash (an
// unknown address, an account with no password, a locked-out account) has to
// cost the same, or the answer's timing tells a caller the address has an
// account. Each such miss runs argon2id at the parameters real hashes use, so
// it allocates what the known account's compare allocates.
func TestSignIn_Argon2idMissesCostWhatAKnownAccountCosts(t *testing.T) {
	hash, err := auth.HashPassword("argon2id", "correct-horse-battery-staple")
	require.NoError(t, err)
	store := &fakeUserStore{byEmail: map[string]*domain.User{
		"known@test.com": {ID: uuid.New(), Email: "known@test.com", PasswordHash: hash},
		"oauth@test.com": {ID: uuid.New(), Email: "oauth@test.com", PasswordHash: auth.OAuthOnlyMarker},
		"saml@test.com":  {ID: uuid.New(), Email: "saml@test.com"},
	}}
	open := NewAuthHandler(store, nil, nil, "secret", 3600, false, "argon2id")
	open.WithLockoutChecker(&fakeLockoutChecker{})
	locked := NewAuthHandler(store, nil, nil, "secret", 3600, false, "argon2id")
	locked.WithLockoutChecker(&fakeLockoutChecker{failCount: 1 << 20})

	doors := []struct {
		name  string
		path  string
		serve func(*AuthHandler) http.HandlerFunc
	}{
		{"login", "/api/admin/auth/login", func(h *AuthHandler) http.HandlerFunc { return h.Login }},
		{"token", "/api/v1/auth/token", func(h *AuthHandler) http.HandlerFunc { return h.Token }},
	}
	for _, door := range doors {
		signIn := func(h *AuthHandler, email string) uint64 {
			req := httptest.NewRequest(http.MethodPost, door.path, strings.NewReader(makeLoginBody(email, "wrong-password")))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			n := bytesAllocated(func() { door.serve(h)(rr, req) })
			require.Equal(t, http.StatusUnauthorized, rr.Code, "%s %s", door.name, email)
			return n
		}
		known := signIn(open, "known@test.com")
		misses := []struct {
			name  string
			h     *AuthHandler
			email string
		}{
			{"unknown address", open, "nobody@test.com"},
			{"address with a control character", open, "nobody\u0001@test.com"},
			{"oauth-only account", open, "oauth@test.com"},
			{"account with no password", open, "saml@test.com"},
			{"locked-out account", locked, "known@test.com"},
		}
		for _, miss := range misses {
			got := signIn(miss.h, miss.email)
			if got < known/2 {
				t.Errorf("%s, %s: allocated %d bytes, a known account's wrong password allocates %d",
					door.name, miss.name, got, known)
			}
		}
	}
}
