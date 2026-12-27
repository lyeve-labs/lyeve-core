package auth

import (
	"errors"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// memberTokenType is the "typ" claim of a member token.
const memberTokenType = "member"

// memberChallengeType is the "typ" claim of a member's second-factor
// challenge.
const memberChallengeType = "member_challenge"

// memberParser is defaultParser for the member audience.
var memberParser = jwt.NewParser(
	jwt.WithIssuer(security.JWTIssuer),
	jwt.WithAudience(security.MemberAudience),
	jwt.WithValidMethods([]string{"EdDSA", "HS256"}),
	jwt.WithExpirationRequired(),
)

// SignMember signs the token of a person signed in to one built site. Its
// audience is security.MemberAudience, which no other verifier accepts, so
// it is worth nothing outside the routes that declare RouteDecl.Members.
//
// The only role it carries is core.RoleSiteMember, whatever else the account
// holds. It carries no email address, because the site's own server keeps the
// token. tokenVersion and authTime are the ones Sign takes. A token that
// names no site is refused.
func SignMember(secret string, expirySecs int64, userID uuid.UUID, tenantID, site string, tokenVersion int, authTime time.Time) (string, error) {
	if site == "" {
		return "", errors.New("member token: no site")
	}
	now := time.Now()
	return signClaims(secret, Claims{
		UserID:       userID.String(),
		Roles:        []string{core.RoleSiteMember},
		TenantID:     tenantID,
		TokenVersion: tokenVersion,
		TokenType:    memberTokenType,
		AuthTime:     unixOrZero(authTime),
		Site:         site,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.New().String(),
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Duration(expirySecs) * time.Second)),
			Issuer:    security.JWTIssuer,
			Audience:  jwt.ClaimStrings{security.MemberAudience},
		},
	})
}

// SignMemberChallenge is SignChallenge for a member's sign-in at one site. Its
// audience is security.MemberAudience, so no staff route completes it, and its
// type keeps it from passing for a member token. tokenVersion lets the
// completion refuse a challenge from before the account's sessions were ended.
func SignMemberChallenge(secret string, userID uuid.UUID, tenantID, site string, tokenVersion int) (string, error) {
	if site == "" {
		return "", errors.New("member challenge: no site")
	}
	now := time.Now()
	return signClaims(secret, Claims{
		UserID:       userID.String(),
		Roles:        []string{core.RoleSiteMember},
		TenantID:     tenantID,
		TokenVersion: tokenVersion,
		MFAPending:   true,
		TokenType:    memberChallengeType,
		Site:         site,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.New().String(),
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(challengeTTL)),
			Issuer:    security.JWTIssuer,
			Audience:  jwt.ClaimStrings{security.MemberAudience},
		},
	})
}

// ParseMemberChallenge validates a challenge SignMemberChallenge signed. It
// refuses a staff challenge and a member token.
func ParseMemberChallenge(secrets []string, tokenStr string) (*Claims, error) {
	claims, err := parseMultiWith(memberParser, secrets, tokenStr)
	if err != nil {
		return nil, err
	}
	if claims.TokenType != memberChallengeType || !claims.MFAPending || claims.Site == "" || claims.ID == "" {
		return nil, errors.New("not a member challenge")
	}
	return claims, nil
}

// ParseMember validates a member token against each secret in order, as
// ParseMulti does a session. It refuses every other audience and type, and a
// token that names no site or any role beside core.RoleSiteMember.
func ParseMember(secrets []string, tokenStr string) (*Claims, error) {
	claims, err := parseMultiWith(memberParser, secrets, tokenStr)
	if err != nil {
		return nil, err
	}
	if claims.TokenType != memberTokenType || claims.Site == "" || !core.MemberOnly(claims.Roles) {
		return nil, errors.New("not a member token")
	}
	return claims, nil
}

// NamesMemberAudience reports whether tokenStr says it is a member token. It
// verifies nothing, so it may decide a refusal and never an admission.
func NamesMemberAudience(tokenStr string) bool {
	var claims jwt.RegisteredClaims
	// The claims are decoded before an unknown algorithm is reported, and a
	// string that is no token leaves them empty.
	_, _, _ = jwt.NewParser().ParseUnverified(tokenStr, &claims)
	return slices.Contains(claims.Audience, security.MemberAudience)
}
