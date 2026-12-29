package security_test

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// ParseJWT is what a plugin's own transport verifies a session with, so a
// site member's token opens none of them.
func TestParse_RefusesAMemberToken(t *testing.T) {
	const secret = "test-secret-at-least-32-bytes-long!"
	token, err := auth.SignMember(secret, 900, uuid.New(), "acme", "site-1", 0, time.Now())
	require.NoError(t, err)
	claims, err := security.ParseJWT(secret, token)
	require.ErrorIs(t, err, jwt.ErrTokenInvalidAudience)
	require.Nil(t, claims)
}
