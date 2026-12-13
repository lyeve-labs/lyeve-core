package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetPassword stores a new password hash for the account, which is all a
// confirmed reset changes on the account row the sign-in reads.
func resetPassword(t *testing.T, users *fakeUserStore, email, password string) {
	t.Helper()
	hash, err := auth.HashPassword("bcrypt", password)
	require.NoError(t, err)
	users.mu.Lock()
	defer users.mu.Unlock()
	u := *users.byEmail[email]
	u.PasswordHash = hash
	users.byEmail[email] = &u
}

// A confirmed reset proves the owner holds the account's mailbox, and the
// attempts spent before it guessed a password that no longer exists. The
// owner signs in with the new password at once, from the network that was
// locked and after the account reached its ceiling. The reset is written to
// the account row, not sent to this handler, which is how a reset served by
// another replica reaches it.
func TestLockout_PasswordResetLiftsLockout(t *testing.T) {
	t.Parallel()
	const fresh = "a-new-password-after-the-reset"
	for _, backend := range lockoutBackends {
		for _, route := range passwordRoutes {
			t.Run(backend+"/"+route.name+"/network", func(t *testing.T) {
				t.Parallel()
				users, _ := oneUser(t)
				h := lockoutHandler(users, nil, backend)
				const addr = "203.0.113.7:4000"
				for i := 0; i < h.MaxFailedAttempts; i++ {
					require.Equal(t, http.StatusUnauthorized, signInFrom(h, route.path, route.call, addr, "wrong-password"), "attempt %d", i+1)
				}
				require.Equal(t, http.StatusUnauthorized, signInFrom(h, route.path, route.call, addr, "correct-horse-battery-staple"),
					"the network is locked before the reset")
				resetPassword(t, users, "user@test.com", fresh)
				assert.Equal(t, http.StatusOK, signInFrom(h, route.path, route.call, addr, fresh),
					"the new password signs in from the network that was locked")
			})
			t.Run(backend+"/"+route.name+"/ceiling", func(t *testing.T) {
				t.Parallel()
				users, _ := oneUser(t)
				h := lockoutHandler(users, nil, backend)
				for n := 0; n < accountAttemptCeiling; n++ {
					addr := fmt.Sprintf("10.20.%d.%d:4000", n/250, n%250+1)
					require.Equal(t, http.StatusUnauthorized, signInFrom(h, route.path, route.call, addr, "wrong-password"), "attempt %d", n+1)
				}
				resetPassword(t, users, "user@test.com", fresh)
				assert.Equal(t, http.StatusOK, signInFrom(h, route.path, route.call, "198.51.100.200:4000", fresh),
					"the new password signs in after the account reached its ceiling")
			})
		}
	}
}
