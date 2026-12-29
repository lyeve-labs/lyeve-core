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

const memberSecret = "test-secret-at-least-32-bytes-long!!"

func memberToken(t *testing.T, user uuid.UUID) string {
	t.Helper()
	token, err := auth.SignMember(memberSecret, 900, user, "acme", "site-1", 3, time.Unix(1_700_000_000, 0))
	require.NoError(t, err)
	return token
}

func TestParseMember_AcceptsOnlyItsAudience(t *testing.T) {
	user := uuid.New()
	token := memberToken(t, user)
	claims, err := auth.ParseMember([]string{"another-secret-of-32-bytes-or-more", memberSecret}, token)
	require.NoError(t, err)
	assert.Equal(t, &core.AuthClaims{
		UserID: user.String(), Roles: []string{core.RoleSiteMember}, TenantID: "acme",
		MemberSite: "site-1", AuthTime: 1_700_000_000,
	}, claims.AuthClaims())
	assert.Equal(t, 3, claims.TokenVersion)

	session, err := auth.Sign(memberSecret, 900, user, "person@example.com", []string{"editor"}, "acme", 3, time.Now())
	require.NoError(t, err)
	_, err = auth.ParseMember([]string{memberSecret}, session)
	require.ErrorIs(t, err, jwt.ErrTokenInvalidAudience)

	valid := func() jwt.MapClaims {
		return jwt.MapClaims{
			"sub": user.String(), "iss": security.JWTIssuer, "aud": security.MemberAudience, "typ": "member",
			"site": "site-1", "roles": []string{core.RoleSiteMember}, "exp": time.Now().Add(time.Hour).Unix(),
		}
	}
	signed := func(claims jwt.MapClaims) string {
		token, err := security.SignMap(memberSecret, claims)
		require.NoError(t, err)
		return token
	}
	_, err = auth.ParseMember([]string{memberSecret}, signed(valid()))
	require.NoError(t, err)
	for name, change := range map[string]func(jwt.MapClaims){
		"another type":       func(c jwt.MapClaims) { c["typ"] = "session" },
		"no type":            func(c jwt.MapClaims) { delete(c, "typ") },
		"no site":            func(c jwt.MapClaims) { delete(c, "site") },
		"a staff role":       func(c jwt.MapClaims) { c["roles"] = []string{core.RoleSiteMember, "admin"} },
		"no role":            func(c jwt.MapClaims) { delete(c, "roles") },
		"expired":            func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
		"no expiry":          func(c jwt.MapClaims) { delete(c, "exp") },
		"another issuer":     func(c jwt.MapClaims) { c["iss"] = "someone-else" },
		"the staff audience": func(c jwt.MapClaims) { c["aud"] = security.JWTAudience },
	} {
		t.Run(name, func(t *testing.T) {
			c := valid()
			change(c)
			_, err := auth.ParseMember([]string{memberSecret}, signed(c))
			require.Error(t, err)
		})
	}
}

func TestParse_RefusesAMemberToken(t *testing.T) {
	token := memberToken(t, uuid.New())
	_, err := auth.Parse(memberSecret, token)
	require.ErrorIs(t, err, jwt.ErrTokenInvalidAudience)
	_, err = auth.ParseMulti([]string{memberSecret}, token)
	require.ErrorIs(t, err, jwt.ErrTokenInvalidAudience)
}

// A session whose claims name a site is still no member.
func TestAuthClaims_OnlyAMemberTokenNamesASite(t *testing.T) {
	c := &auth.Claims{TokenType: "session", Site: "site-1"}
	assert.Empty(t, c.AuthClaims().MemberSite)
}

func TestSignMember_RefusesNoSite(t *testing.T) {
	token, err := auth.SignMember(memberSecret, 900, uuid.New(), "acme", "", 0, time.Now())
	require.Error(t, err)
	assert.Empty(t, token)
}

func TestNamesMemberAudience(t *testing.T) {
	session, err := auth.Sign(memberSecret, 900, uuid.New(), "person@example.com", []string{"editor"}, "acme", 0, time.Now())
	require.NoError(t, err)
	assert.True(t, auth.NamesMemberAudience(memberToken(t, uuid.New())))
	for _, other := range []string{session, "", "a.b.c", "no token", core.AdminTokenPrefix + "x"} {
		assert.False(t, auth.NamesMemberAudience(other), other)
	}
}
