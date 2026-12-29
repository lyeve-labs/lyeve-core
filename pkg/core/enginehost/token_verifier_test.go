package enginehost

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// A plugin that takes a token outside a request header verifies it through
// security.VerifyJWT and the scoped host it was started with. That host
// serves no signing secret without the grant for it, and the token is checked
// all the same.
func TestVerifyJWT_NeedsNoGrantToReadTheSigningSecret(t *testing.T) {
	const rotated = "rotated-secret-at-least-32-bytes-long"
	list := &config.Config{JWTSecret: jwtTestSecret, JWTSecrets: []string{jwtTestSecret, rotated}}
	single := &config.Config{JWTSecret: jwtTestSecret}
	account := uuid.New()
	sign := func(secret string, secs int64) string {
		token, err := auth.Sign(secret, secs, account, "a@example.com", []string{"viewer"}, "t1", 3, time.Now())
		require.NoError(t, err)
		return token
	}

	for _, tc := range []struct {
		name  string
		cfg   *config.Config
		token string
		ok    bool
	}{
		{"the active secret", list, sign(jwtTestSecret, 60), true},
		{"an older secret of the rotation list", list, sign(rotated, 60), true},
		{"a single secret", single, sign(jwtTestSecret, 60), true},
		{"a secret the engine does not hold", list, sign("another-install's-signing-secret-key", 60), false},
		{"an expired token", list, sign(jwtTestSecret, -60), false},
		{"no token", list, "", false},
		{"an engine with no secret", &config.Config{}, sign(jwtTestSecret, 60), false},
		{"an engine with no configuration", nil, sign(jwtTestSecret, 60), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := core.NewScopedHost(&engineHost{cfg: tc.cfg}, "test", core.CapRoutes)
			_, served := host.Secrets("jwt_secrets")
			require.False(t, served, "the scoped host serves the signing secrets")

			claims, err := security.VerifyJWT(host, tc.token)
			if !tc.ok {
				require.Error(t, err)
				assert.Nil(t, claims)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, account.String(), claims.UserID)
			assert.Equal(t, "t1", claims.TenantID)
		})
	}
}
