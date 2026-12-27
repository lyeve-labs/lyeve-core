package auth_test

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// The two functions that sign an engine session refuse a list holding only the
// site member role, so a caller that forgets to check gets an error and no
// token. A token of another audience is no engine session and still signs.
func TestSessionSigners_RefuseAMemberOnlyList(t *testing.T) {
	const secret = "test-secret-at-least-32-bytes-long!!"
	signers := map[string]func(roles []string) (string, error){
		"auth.Sign": func(roles []string) (string, error) {
			return auth.Sign(secret, 3600, uuid.New(), "person@example.com", roles, "acme", 1, time.Now())
		},
		"security.SignJWT": func(roles []string) (string, error) {
			return security.SignJWT(secret, 3600, uuid.New(), "person@example.com", roles, "acme", 1)
		},
	}
	for name, sign := range signers {
		t.Run(name, func(t *testing.T) {
			token, err := sign([]string{core.RoleSiteMember})
			require.ErrorIs(t, err, core.ErrAccountInactive)
			assert.Empty(t, token)

			for _, roles := range [][]string{nil, {"member"}, {core.RoleSiteMember, "editor"}} {
				token, err := sign(roles)
				require.NoError(t, err, "%v", roles)
				claims, err := auth.Parse(secret, token)
				require.NoError(t, err)
				assert.Equal(t, roles, claims.Roles)
			}
		})
	}

	t.Run("another audience", func(t *testing.T) {
		token, err := security.SignMap(secret, jwt.MapClaims{
			"sub": uuid.NewString(), "aud": "another-audience", "iss": security.JWTIssuer,
			"roles": []string{core.RoleSiteMember}, "exp": time.Now().Add(time.Hour).Unix(),
		})
		require.NoError(t, err)
		_, err = auth.Parse(secret, token)
		require.Error(t, err, "no engine route accepts it")
	})
}
