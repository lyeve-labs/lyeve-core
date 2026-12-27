package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

const (
	memberTenant  = "acme"
	memberSite    = "site-1"
	memberAddress = "client@example.com"
	memberVisitor = "203.0.113.7"
)

// countedLockouts counts the attempts a sign-in reserved.
type countedLockouts struct {
	LockoutChecker
	mu       sync.Mutex
	reserved int
}

func (c *countedLockouts) ReserveAttempt(ctx context.Context, key uuid.UUID, limit int) (Reservation, bool, error) {
	c.mu.Lock()
	c.reserved++
	c.mu.Unlock()
	return c.LockoutChecker.ReserveAttempt(ctx, key, limit)
}

func (c *countedLockouts) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reserved
}

// countedRisk counts the sign-ins the risk assessor was told of.
type countedRisk struct {
	security.DeviceRiskAssessor
	mu      sync.Mutex
	records []security.DeviceFingerprint
}

func (c *countedRisk) Assess(context.Context, uuid.UUID, security.DeviceFingerprint) (*security.RiskAssessment, error) {
	return &security.RiskAssessment{}, nil
}

func (c *countedRisk) RecordLogin(_ context.Context, _ uuid.UUID, fp security.DeviceFingerprint, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, fp)
	return nil
}

// memberDoorRig is a member door over one database, wired as the admin router
// wires it, with the staff handler it shares.
type memberDoorRig struct {
	t        *testing.T
	pool     db.DB
	users    *db.UserStore
	staff    *AuthHandler
	members  core.MemberSessions
	homes    *fakeMemberships
	mfa      *enrolledAccounts
	totp     string
	lockouts *countedLockouts
	risk     *countedRisk

	mu      sync.Mutex
	granted map[uuid.UUID]bool
	asked   []uuid.UUID
}

func newMemberDoorRig(t *testing.T, pool db.DB) *memberDoorRig {
	t.Helper()
	secret := testConfig().JWTSecret
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "LyEve", AccountName: memberAddress})
	require.NoError(t, err)
	enc, err := security.EncryptSecret(key.Secret(), secret)
	require.NoError(t, err)
	users := db.NewUserStore(pool)
	rg := &memberDoorRig{
		t: t, pool: pool, users: users, homes: newFakeMemberships(), totp: key.Secret(),
		mfa:      &enrolledAccounts{enc: enc, ids: map[uuid.UUID]bool{}},
		lockouts: &countedLockouts{LockoutChecker: NewInMemoryLockout(0, 0)}, risk: &countedRisk{},
		granted: map[uuid.UUID]bool{},
	}
	rg.staff = NewAuthHandler(users, rg.mfa, pool, secret, 900, false)
	rg.staff.WithMemberships(rg.homes)
	rg.staff.WithRefreshTokenStore(auth.NewRefreshTokenStore(auth.NewMemoryBackend(), "cms-test"), time.Hour)
	rg.staff.WithLockoutChecker(rg.lockouts)
	rg.staff.WithDeviceRiskAssessor(rg.risk)
	rg.members = &memberSessions{h: rg.staff, accounts: users}
	return rg
}

// eachMemberDialect runs fn over a rig of its own on every dialect the run
// covers.
func eachMemberDialect(t *testing.T, fn func(t *testing.T, rg *memberDoorRig)) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	eachProviderDialect(t, func(t *testing.T, pool db.DB) { fn(t, newMemberDoorRig(t, pool)) })
}

func in(tenant string) context.Context { return core.WithTenantID(context.Background(), tenant) }

// member creates a member of memberTenant the way a sign-up does, and grants
// it memberSite.
func (rg *memberDoorRig) member(address string) *domain.User {
	rg.t.Helper()
	hash, err := auth.HashPassword("bcrypt", tokenTestPassword)
	require.NoError(rg.t, err)
	u, _, err := rg.users.CreateTenantLocal(context.Background(), memberTenant, address, hash, []string{core.RoleSiteMember}, false)
	require.NoError(rg.t, err)
	rg.grant(u.ID, true)
	return u
}

// account creates an account by its install-wide address, granted memberSite
// so that only the engine's own rules can refuse it.
func (rg *memberDoorRig) account(address, tenant string, roles ...string) *domain.User {
	rg.t.Helper()
	hash, err := auth.HashPassword("bcrypt", tokenTestPassword)
	require.NoError(rg.t, err)
	u, err := rg.users.Create(context.Background(), address, hash, roles, tenant)
	require.NoError(rg.t, err)
	rg.grant(u.ID, true)
	return u
}

func (rg *memberDoorRig) grant(id uuid.UUID, ok bool) {
	rg.mu.Lock()
	defer rg.mu.Unlock()
	rg.granted[id] = ok
}

func (rg *memberDoorRig) admit(_ context.Context, id uuid.UUID) (bool, error) {
	rg.mu.Lock()
	defer rg.mu.Unlock()
	rg.asked = append(rg.asked, id)
	return rg.granted[id], nil
}

func (rg *memberDoorRig) door(site string) core.MemberDoor {
	return core.MemberDoor{Site: site, Admit: rg.admit, VisitorAddress: memberVisitor}
}

func (rg *memberDoorRig) signIn(address, password string) (*core.MemberSession, error) {
	return rg.members.SignIn(in(memberTenant), rg.door(memberSite), address, password)
}

// session signs the member in and returns the session it got.
func (rg *memberDoorRig) session(address string) *core.MemberSession {
	rg.t.Helper()
	s, err := rg.signIn(address, tokenTestPassword)
	require.NoError(rg.t, err)
	require.NotEmpty(rg.t, s.Token)
	require.NotEmpty(rg.t, s.RefreshToken)
	return s
}

func (rg *memberDoorRig) code() string {
	rg.t.Helper()
	code, err := totp.GenerateCode(rg.totp, time.Now())
	require.NoError(rg.t, err)
	return code
}

// alive reports whether the token still holds, as every request checks it.
func (rg *memberDoorRig) alive(s *core.MemberSession) bool {
	rg.t.Helper()
	claims := rg.claims(s)
	v, err := rg.users.GetTokenVersion(context.Background(), uuid.MustParse(claims.UserID))
	require.NoError(rg.t, err)
	return claims.TokenVersion >= v
}

func (rg *memberDoorRig) claims(s *core.MemberSession) *auth.Claims {
	rg.t.Helper()
	claims, err := auth.ParseMember([]string{testConfig().JWTSecret}, s.Token)
	require.NoError(rg.t, err)
	return claims
}

func (rg *memberDoorRig) staffPost(handle http.HandlerFunc, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/admin/auth", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handle(rec, r)
	return rec
}

func TestMemberSignIn_AnswersASessionForTheSite(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		s := rg.session("  Client@Example.com ")
		claims := rg.claims(s)
		assert.Equal(t, u.ID.String(), claims.UserID)
		assert.Equal(t, memberTenant, claims.TenantID)
		assert.Equal(t, memberSite, claims.Site)
		assert.NotZero(t, claims.AuthTime)
		assert.Empty(t, claims.Email)
		assert.Equal(t, int64(900), s.ExpiresIn)
		assert.Empty(t, s.ChallengeToken)
		require.Len(t, rg.risk.records, 1)
		assert.Equal(t, memberVisitor, rg.risk.records[0].IP)
	})
}

// Every account that is no member of the site is answered as an address
// nobody holds, whether the password is right or wrong. None of its lockouts
// is spent and no sign-in is recorded for it, so a site cannot lock staff out
// or learn that they exist.
func TestMemberSignIn_OtherTenantStaffAndSuperAdminAreUnknown(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.account("staff@example.com", memberTenant, "editor")
		rg.account("both@example.com", memberTenant, core.RoleSiteMember, "editor")
		rg.account("root@example.com", memberTenant, "super_admin")
		rg.account("homeless-root@example.com", "", "super_admin")
		rg.account("none@example.com", memberTenant)
		rg.account("elsewhere@example.com", "globex", core.RoleSiteMember)
		promoted := rg.member("promoted@example.com")
		_, err := rg.homes.Grant(context.Background(), promoted.ID, memberTenant, []string{"editor"})
		require.NoError(t, err)
		visiting := rg.account("visiting@example.com", "globex", core.RoleSiteMember)
		_, err = rg.homes.Grant(context.Background(), visiting.ID, memberTenant, []string{core.RoleSiteMember})
		require.NoError(t, err)
		rg.grant(rg.member("other-site@example.com").ID, false)
		disabled, yes := rg.member("disabled@example.com"), true
		_, err = rg.users.SetAccountState(context.Background(), disabled.ID, &yes, nil)
		require.NoError(t, err)
		expired, past := rg.member("expired@example.com"), time.Now().Add(-time.Hour)
		pastPtr := &past
		_, err = rg.users.SetAccountState(context.Background(), expired.ID, nil, &pastPtr)
		require.NoError(t, err)
		issued, err := rg.users.EnsureExternalUser(context.Background(), uuid.New(), "issued@example.com", auth.ExternalIssuerMarker, []string{core.RoleSiteMember}, memberTenant)
		require.NoError(t, err)
		rg.grant(issued.ID, true)

		for _, address := range []string{
			"nobody@example.com", "staff@example.com", "both@example.com", "root@example.com", "homeless-root@example.com",
			"none@example.com", "elsewhere@example.com", "promoted@example.com", "visiting@example.com", "other-site@example.com",
			"disabled@example.com", "expired@example.com", "issued@example.com", "nul\x00@example.com", "",
		} {
			for _, password := range []string{tokenTestPassword, "not-the-password"} {
				s, err := rg.signIn(address, password)
				assert.Nil(t, s, address)
				assert.Equal(t, core.ErrMemberRefused, err, "%q: every refusal is the same one", address)
			}
			s, err := rg.members.SignInProven(in(memberTenant), rg.door(memberSite), address)
			assert.Nil(t, s, address)
			assert.Equal(t, core.ErrMemberRefused, err, address)
		}
		assert.Zero(t, rg.lockouts.count(), "an attempt was counted against an account that is no member")
		assert.Empty(t, rg.risk.records)
	})
}

// The engine reads as much for an address nobody holds as for a member's: it
// asks the grant for both, and no id it asks about names a stranger.
func TestMemberSignIn_AsksTheGrantForEveryAddress(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		for _, address := range []string{memberAddress, "nobody@example.com"} {
			_, err := rg.signIn(address, "not-the-password")
			require.ErrorIs(t, err, core.ErrMemberRefused)
		}
		require.Len(t, rg.asked, 2)
		assert.Equal(t, u.ID, rg.asked[0])
		assert.NotEqual(t, uuid.Nil, rg.asked[1])

		door := rg.door(memberSite)
		door.Admit = func(context.Context, uuid.UUID) (bool, error) { return true, nil }
		_, err := rg.members.SignIn(in(memberTenant), door, "nobody@example.com", "")
		assert.ErrorIs(t, err, core.ErrMemberRefused, "a grant that admits every id opens nothing")
		_, err = rg.members.SignInProven(in(memberTenant), door, "nobody@example.com")
		assert.ErrorIs(t, err, core.ErrMemberRefused, "nor does a proven address nobody holds")
	})
}

// A call that cannot read the grant, or that names no tenant, site or grant,
// is an error of its own and never a session.
func TestMemberSessions_FailClosed(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		s := rg.session(memberAddress)
		broken := rg.door(memberSite)
		broken.Admit = func(context.Context, uuid.UUID) (bool, error) { return true, errors.New("driver: gone") }
		calls := map[string]func(context.Context, core.MemberDoor) (*core.MemberSession, error){
			"sign-in": func(ctx context.Context, d core.MemberDoor) (*core.MemberSession, error) {
				return rg.members.SignIn(ctx, d, memberAddress, tokenTestPassword)
			},
			"proven sign-in": func(ctx context.Context, d core.MemberDoor) (*core.MemberSession, error) {
				return rg.members.SignInProven(ctx, d, memberAddress)
			},
			"refresh": func(ctx context.Context, d core.MemberDoor) (*core.MemberSession, error) {
				return rg.members.Refresh(ctx, d, s.RefreshToken)
			},
		}
		for name, call := range calls {
			got, err := call(in(memberTenant), broken)
			assert.Nil(t, got, name)
			assert.ErrorIs(t, err, core.ErrServiceUnavailable, name)
			assert.NotErrorIs(t, err, core.ErrMemberRefused, name)

			_, err = call(context.Background(), rg.door(memberSite))
			assert.ErrorIs(t, err, core.ErrTenantRequired, name)
			_, err = call(in(memberTenant), rg.door(""))
			assert.ErrorIs(t, err, core.ErrValidation, name)
			_, err = call(in(memberTenant), core.MemberDoor{Site: memberSite})
			assert.ErrorIs(t, err, core.ErrValidation, name)
		}
		for range 3 {
			_, err := rg.members.Refresh(in(memberTenant), broken, s.RefreshToken)
			require.ErrorIs(t, err, core.ErrServiceUnavailable)
		}
		_, err := rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
		assert.NoError(t, err, "a refresh that failed on the grant leaves the token it was sent usable")
	})
}

// failingFactors is an MFA store that answers nothing.
type failingFactors struct{ enrolledAccounts }

func (*failingFactors) IsEnabled(context.Context, uuid.UUID) (bool, error) {
	return false, errors.New("driver: gone")
}

func (*failingFactors) GetEnabled(context.Context, uuid.UUID) (string, []string, error) {
	return "", nil, errors.New("driver: gone")
}

func TestMemberSignIn_RequiresMFAWhenEnrolled(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		rg.mfa.enroll(u.ID)
		signIns := map[string]func() (*core.MemberSession, error){
			"password": func() (*core.MemberSession, error) { return rg.signIn(memberAddress, tokenTestPassword) },
			"proven address": func() (*core.MemberSession, error) {
				return rg.members.SignInProven(in(memberTenant), rg.door(memberSite), memberAddress)
			},
		}
		var challenge string
		for name, signIn := range signIns {
			s, err := signIn()
			require.NoError(t, err, name)
			assert.Empty(t, s.Token, name)
			assert.Empty(t, s.RefreshToken, name)
			assert.Equal(t, []string{"totp"}, s.MFAMethods, name)
			require.NotEmpty(t, s.ChallengeToken, name)
			challenge = s.ChallengeToken
		}

		verify := func(tenant, site, challenge, code string) (*core.MemberSession, error) {
			return rg.members.VerifyMFA(in(tenant), rg.door(site), challenge, code)
		}
		_, err := verify(memberTenant, memberSite, challenge, "not-a-code")
		assert.Equal(t, core.ErrMemberRefused, err)
		_, err = verify(memberTenant, "site-2", challenge, rg.code())
		assert.Equal(t, core.ErrMemberRefused, err, "another site")
		_, err = verify("globex", memberSite, challenge, rg.code())
		assert.Equal(t, core.ErrMemberRefused, err, "another tenant")
		rg.grant(u.ID, false)
		_, err = verify(memberTenant, memberSite, challenge, rg.code())
		assert.Equal(t, core.ErrMemberRefused, err, "a grant removed since the password")
		rg.grant(u.ID, true)

		s, err := verify(memberTenant, memberSite, challenge, rg.code())
		require.NoError(t, err, "none of the refusals above spent the code or the challenge")
		assert.Equal(t, memberSite, rg.claims(s).Site)
		assert.NotEmpty(t, s.RefreshToken)

		rg.staff.mfaStore = &failingFactors{}
		_, err = verify(memberTenant, memberSite, challenge, rg.code())
		assert.Equal(t, core.ErrMemberRefused, err, "a spent challenge is refused before the factor is read")
		for name, signIn := range signIns {
			s, err := signIn()
			assert.Nil(t, s, name)
			assert.ErrorIs(t, err, core.ErrServiceUnavailable, name)
		}
	})
}

// A challenge stops working once the account's sessions are ended, or once
// the account becomes staff.
func TestMemberVerifyMFA_RefusesAnAccountThatMovedOn(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		for name, move := range map[string]func(u *domain.User) error{
			"sessions ended": func(u *domain.User) error { return rg.users.BumpTokenVersion(context.Background(), u.ID) },
			"now staff": func(u *domain.User) error {
				_, err := rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{"admin"})
				return err
			},
			"staff in another tenant": func(u *domain.User) error {
				_, err := rg.homes.Grant(context.Background(), u.ID, "globex", []string{"editor"})
				return err
			},
		} {
			address := uuid.NewString() + "@example.com"
			u := rg.member(address)
			rg.mfa.enroll(u.ID)
			s, err := rg.signIn(address, tokenTestPassword)
			require.NoError(t, err)
			require.NoError(t, move(u))
			got, err := rg.members.VerifyMFA(in(memberTenant), rg.door(memberSite), s.ChallengeToken, rg.code())
			assert.Nil(t, got, name)
			assert.Equal(t, core.ErrMemberRefused, err, name)
		}
	})
}

// Failures on two replicas add up to one lockout, and the lockout answers the
// right password as it answers a wrong one. It holds for the network the
// failures came from, so one visitor cannot keep a member out for everyone.
func TestMemberSignIn_LockoutHoldsAcrossTwoHandlers(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		backend := auth.NewFlushProtectedBackend(auth.NewMemoryBackend())
		h1, h2 := replicaPair(rg.users, rg.mfa, backend)
		replicas := []*memberSessions{{h: h1, accounts: rg.users}, {h: h2, accounts: rg.users}}
		for i := range h1.MaxFailedAttempts {
			_, err := replicas[i%2].SignIn(in(memberTenant), rg.door(memberSite), memberAddress, "not-the-password")
			require.Equal(t, core.ErrMemberRefused, err)
		}
		for i, m := range replicas {
			s, err := m.SignIn(in(memberTenant), rg.door(memberSite), memberAddress, tokenTestPassword)
			assert.Nil(t, s)
			assert.Equal(t, core.ErrMemberRefused, err, "replica %d", i)
		}
		elsewhere := rg.door(memberSite)
		elsewhere.VisitorAddress = "198.51.100.4"
		_, err := replicas[0].SignIn(in(memberTenant), elsewhere, memberAddress, tokenTestPassword)
		assert.NoError(t, err, "the member's own network")

		for range 3 {
			_, err := replicas[0].SignIn(in(memberTenant), core.MemberDoor{Site: memberSite, Admit: rg.admit, VisitorAddress: "not an address"}, memberAddress, "not-the-password")
			require.Equal(t, core.ErrMemberRefused, err)
		}
		for range 2 {
			_, err := replicas[1].SignIn(in(memberTenant), core.MemberDoor{Site: memberSite, Admit: rg.admit}, memberAddress, "not-the-password")
			require.Equal(t, core.ErrMemberRefused, err)
		}
		_, err = replicas[1].SignIn(in(memberTenant), core.MemberDoor{Site: memberSite, Admit: rg.admit, VisitorAddress: "junk"}, memberAddress, tokenTestPassword)
		assert.Equal(t, core.ErrMemberRefused, err, "visitors with no address count as one network")
	})
}

// A sign-in with no free compare slot is an outage the caller may retry for a
// member and a stranger alike, and spends no attempt.
func TestMemberSignIn_WithoutCapacityIsAnOutage(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		rg.staff.compares = newCompareBound(func() int { return 1 }, time.Millisecond, hashVerifier{})
		require.True(t, rg.staff.compares.acquire(context.Background()))
		for range rg.staff.MaxFailedAttempts + 1 {
			for _, address := range []string{memberAddress, "nobody@example.com"} {
				_, err := rg.signIn(address, tokenTestPassword)
				require.ErrorIs(t, err, core.ErrServiceUnavailable, address)
				require.NotErrorIs(t, err, core.ErrMemberRefused, address)
			}
		}
		rg.staff.compares.release()
		_, err := rg.signIn(memberAddress, tokenTestPassword)
		assert.NoError(t, err)
	})
}

// A member's refresh token is no token at the staff route, and a staff one is
// none at the member door or at another site. The refusal leaves the token as
// it was, so nobody can end a session by presenting it at the wrong door.
func TestRefresh_RefusesAMemberFamily(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		// A home membership makes the account staff, so nothing but the
		// family's own kind refuses it at the staff route.
		s := rg.session(memberAddress)
		_, err := rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{"admin"})
		require.NoError(t, err)
		rec := rg.staffPost(rg.staff.Refresh, `{"refresh_token":"`+s.RefreshToken+`"}`)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Empty(t, rec.Result().Cookies())
		_, err = rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{core.RoleSiteMember})
		require.NoError(t, err)

		refresh := func(tenant, site, token string) (*core.MemberSession, error) {
			return rg.members.Refresh(in(tenant), rg.door(site), token)
		}
		_, err = refresh(memberTenant, "site-2", s.RefreshToken)
		assert.Equal(t, core.ErrMemberRefused, err, "another site")
		_, err = refresh("globex", memberSite, s.RefreshToken)
		assert.Equal(t, core.ErrMemberRefused, err, "another tenant")

		next, err := refresh(memberTenant, memberSite, s.RefreshToken)
		require.NoError(t, err, "the refusals above left the token usable")
		assert.NotEqual(t, s.RefreshToken, next.RefreshToken)
		assert.Equal(t, rg.claims(s).AuthTime, rg.claims(next).AuthTime, "a refresh is no new sign-in")

		staff, err := rg.staff.refreshTokenStore.IssueForSession(context.Background(), u.ID.String(), memberTenant, u.TokenVersion, time.Hour, time.Now())
		require.NoError(t, err)
		_, err = refresh(memberTenant, memberSite, staff.RefreshToken)
		assert.Equal(t, core.ErrMemberRefused, err, "a staff family")
		_, err = rg.staff.refreshTokenStore.Rotate(context.Background(), staff.RefreshToken, time.Hour)
		assert.NoError(t, err, "the staff family is untouched")

		_, err = refresh(memberTenant, memberSite, "junk")
		assert.Equal(t, core.ErrMemberRefused, err)
	})
}

// A challenge completes only at the door that issued it, and the refusal
// spends nothing.
func TestMFAVerify_RefusesAMemberChallenge(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		rg.mfa.enroll(u.ID)
		s, err := rg.signIn(memberAddress, tokenTestPassword)
		require.NoError(t, err)
		_, err = rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{"admin"})
		require.NoError(t, err)
		rec := rg.staffPost(rg.staff.MFAVerify, makeMFAVerifyBody(s.ChallengeToken, rg.code()))
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		_, err = rg.staff.CompleteMFAChallenge(context.Background(), s.ChallengeToken)
		assert.ErrorIs(t, err, core.ErrMFAChallengeInvalid)
		_, err = auth.ParseMember([]string{testConfig().JWTSecret}, s.ChallengeToken)
		assert.Error(t, err, "a challenge is no member token")

		_, err = rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{core.RoleSiteMember})
		require.NoError(t, err)
		staff, err := auth.SignChallenge(testConfig().JWTSecret, u.ID, memberAddress, []string{core.RoleSiteMember}, memberTenant)
		require.NoError(t, err)
		for name, token := range map[string]string{"a staff challenge": staff, "a member token": signMember(t, u.ID, memberTenant, memberSite, u.TokenVersion)} {
			_, err = rg.members.VerifyMFA(in(memberTenant), rg.door(memberSite), token, rg.code())
			assert.Equal(t, core.ErrMemberRefused, err, name)
		}
		_, err = rg.members.VerifyMFA(in(memberTenant), rg.door(memberSite), s.ChallengeToken, rg.code())
		assert.NoError(t, err, "the refusals above left the challenge and the code usable")
	})
}

func TestMemberRefresh_StopsWhenTheGrantIsGone(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		for name, end := range map[string]func(u *domain.User){
			"grant removed": func(u *domain.User) { rg.grant(u.ID, false) },
			"now staff": func(u *domain.User) {
				_, err := rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{"editor"})
				require.NoError(t, err)
			},
		} {
			address := uuid.NewString() + "@example.com"
			u := rg.member(address)
			s := rg.session(address)
			end(u)
			_, err := rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
			assert.Equal(t, core.ErrMemberRefused, err, name)

			rg.grant(u.ID, true)
			_, err = rg.homes.Grant(context.Background(), u.ID, memberTenant, []string{core.RoleSiteMember})
			require.NoError(t, err)
			_, err = rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
			assert.Equal(t, core.ErrMemberRefused, err, "%s: the family ended for good", name)
			rg.session(address)
		}
	})
}

// A role in another tenant beside the member role makes the account staff
// there, so no call at its home site treats it as a member. The member role
// in another tenant changes nothing.
func TestMemberSessions_RefuseARoleInAnotherTenant(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		ctx := context.Background()
		u := rg.member(memberAddress)
		_, err := rg.homes.Grant(ctx, u.ID, "globex", []string{core.RoleSiteMember})
		require.NoError(t, err)
		s := rg.session(memberAddress)
		s, err = rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
		require.NoError(t, err, "a member of two tenants is still a member")

		_, err = rg.homes.Grant(ctx, u.ID, "initech", []string{core.RoleSiteMember, "editor"})
		require.NoError(t, err)
		for name, call := range map[string]func() (*core.MemberSession, error){
			"sign-in": func() (*core.MemberSession, error) { return rg.signIn(memberAddress, tokenTestPassword) },
			"proven sign-in": func() (*core.MemberSession, error) {
				return rg.members.SignInProven(in(memberTenant), rg.door(memberSite), memberAddress)
			},
			"refresh": func() (*core.MemberSession, error) {
				return rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
			},
		} {
			got, err := call()
			assert.Nil(t, got, name)
			assert.Equal(t, core.ErrMemberRefused, err, name)
		}
		assert.ErrorIs(t, rg.members.SetPassword(in(memberTenant), u.ID, "Another-passw0rd!"), core.ErrNotFound)
		assert.ErrorIs(t, rg.members.SetState(in(memberTenant), u.ID, true), core.ErrNotFound)

		require.NoError(t, rg.homes.Revoke(ctx, u.ID, "initech"))
		rg.session(memberAddress)
	})
}

// Memberships that cannot be read are an outage, not a member with none.
func TestMemberSignIn_UnreadableMembershipsAreAnOutage(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		rg.staff.WithMemberships(unlistedMemberships{rg.homes})
		s, err := rg.signIn(memberAddress, tokenTestPassword)
		assert.Nil(t, s)
		assert.ErrorIs(t, err, core.ErrServiceUnavailable)
		assert.NotErrorIs(t, err, core.ErrMemberRefused)
	})
}

// Two requests that trade one refresh token at once are told apart from a
// theft: the first retry gets the same successor, and a later one a conflict.
func TestMemberRefresh_ASecondTradeIsAConflict(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		s := rg.session(memberAddress)
		trade := func() (*core.MemberSession, error) {
			return rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
		}
		first, err := trade()
		require.NoError(t, err)
		again, err := trade()
		require.NoError(t, err)
		assert.Equal(t, first.RefreshToken, again.RefreshToken)
		_, err = trade()
		assert.ErrorIs(t, err, core.ErrConflict)
		assert.NotErrorIs(t, err, core.ErrMemberRefused)
	})
}

func TestMemberSignOut_EndsTheSession(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		s := rg.session(memberAddress)
		for name, end := range map[string]func() error{
			"another site":   func() error { return rg.members.SignOut(in(memberTenant), "site-2", s.RefreshToken) },
			"no site":        func() error { return rg.members.SignOut(in(memberTenant), "", s.RefreshToken) },
			"another tenant": func() error { return rg.members.SignOut(in("globex"), memberSite, s.RefreshToken) },
			"a forged token": func() error {
				return rg.members.SignOut(in(memberTenant), memberSite, s.RefreshToken[:37]+"forged")
			},
			"junk": func() error { return rg.members.SignOut(in(memberTenant), memberSite, "junk") },
		} {
			assert.NoError(t, end(), name)
			assert.True(t, rg.alive(s), "%s ended the session", name)
		}
		assert.ErrorIs(t, rg.members.SignOut(context.Background(), memberSite, s.RefreshToken), core.ErrTenantRequired)

		require.NoError(t, rg.members.SignOut(in(memberTenant), memberSite, s.RefreshToken))
		assert.False(t, rg.alive(s), "a copied token outlived the sign-out")
		_, err := rg.staff.refreshTokenStore.RotateMember(context.Background(), s.RefreshToken, memberTenant, memberSite, time.Hour)
		assert.ErrorIs(t, err, auth.ErrFamilyRevoked)
		_, err = rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
		assert.Equal(t, core.ErrMemberRefused, err)
	})
}

// A sign-out ends every session of the member, so a token whose own session is
// over must not reach the sessions that came after it.
func TestMemberSignOut_ADeadTokenLeavesNewerSessions(t *testing.T) {
	signOut := func(t *testing.T, rg *memberDoorRig, s *core.MemberSession) {
		t.Helper()
		require.NoError(t, rg.members.SignOut(in(memberTenant), memberSite, s.RefreshToken))
	}
	for name, kill := range map[string]func(t *testing.T, rg *memberDoorRig) *core.MemberSession{
		"its family was signed out": func(t *testing.T, rg *memberDoorRig) *core.MemberSession {
			first := rg.session(memberAddress)
			renewed, err := rg.members.Refresh(in(memberTenant), rg.door(memberSite), first.RefreshToken)
			require.NoError(t, err)
			signOut(t, rg, renewed)
			return first
		},
		"another device signed out": func(t *testing.T, rg *memberDoorRig) *core.MemberSession {
			first, other := rg.session(memberAddress), rg.session(memberAddress)
			signOut(t, rg, other)
			return first
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
				rg.member(memberAddress)
				dead := kill(t, rg)
				require.False(t, rg.alive(dead))

				newer := rg.session(memberAddress)
				signOut(t, rg, dead)
				assert.True(t, rg.alive(newer), "a dead refresh token ended a newer session")
				_, err := rg.members.Refresh(in(memberTenant), rg.door(memberSite), newer.RefreshToken)
				assert.NoError(t, err)
				_, err = rg.staff.refreshTokenStore.RotateMember(context.Background(), dead.RefreshToken, memberTenant, memberSite, time.Hour)
				assert.ErrorIs(t, err, auth.ErrFamilyRevoked)
			})
		})
	}
}

func TestMemberSetPassword_EndsEverySession(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		one, two := rg.session(memberAddress), rg.session(memberAddress)
		const next = "Another-Password-42"

		var refused *core.PasswordViolation
		require.ErrorAs(t, rg.members.SetPassword(in(memberTenant), u.ID, "short"), &refused)
		assert.True(t, rg.alive(one), "a refused password ended a session")

		require.NoError(t, rg.members.SetPassword(in(memberTenant), u.ID, next))
		for i, s := range []*core.MemberSession{one, two} {
			assert.False(t, rg.alive(s), "session %d", i)
			_, err := rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
			assert.Equal(t, core.ErrMemberRefused, err, "session %d", i)
		}
		_, err := rg.signIn(memberAddress, tokenTestPassword)
		assert.Equal(t, core.ErrMemberRefused, err, "the old password")
		_, err = rg.signIn(memberAddress, next)
		assert.NoError(t, err)
	})
}

func TestMemberSetState_DisablesAndEnables(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		s := rg.session(memberAddress)
		require.NoError(t, rg.members.SetState(in(memberTenant), u.ID, true))
		assert.False(t, rg.alive(s))
		_, err := rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
		assert.Equal(t, core.ErrMemberRefused, err)
		_, err = rg.signIn(memberAddress, tokenTestPassword)
		assert.Equal(t, core.ErrMemberRefused, err)

		require.NoError(t, rg.members.SetState(in(memberTenant), u.ID, false))
		_, err = rg.members.Refresh(in(memberTenant), rg.door(memberSite), s.RefreshToken)
		assert.Equal(t, core.ErrMemberRefused, err, "enabling brought an ended session back")
		rg.session(memberAddress)
	})
}

// A site's plugin changes no account but a member of its own tenant.
func TestMemberSetPasswordAndState_RefuseEveryOtherAccount(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		accounts := map[string]*domain.User{
			"staff":            rg.account("staff@example.com", memberTenant, "editor"),
			"member and staff": rg.account("both@example.com", memberTenant, core.RoleSiteMember, "admin"),
			"super admin":      rg.account("root@example.com", memberTenant, "super_admin"),
			"another tenant":   rg.account("elsewhere@example.com", "globex", core.RoleSiteMember),
			"nobody":           {ID: uuid.New()},
		}
		promoted := rg.member("promoted@example.com")
		_, err := rg.homes.Grant(context.Background(), promoted.ID, memberTenant, []string{"editor"})
		require.NoError(t, err)
		accounts["staff by membership"] = promoted
		for name, u := range accounts {
			assert.ErrorIs(t, rg.members.SetPassword(in(memberTenant), u.ID, "Another-Password-42"), core.ErrNotFound, name)
			for _, disabled := range []bool{true, false} {
				assert.ErrorIs(t, rg.members.SetState(in(memberTenant), u.ID, disabled), core.ErrNotFound, name)
			}
			if name == "nobody" {
				continue
			}
			now, err := rg.users.GetByID(context.Background(), u.ID)
			require.NoError(t, err)
			assert.Equal(t, u.PasswordHash, now.PasswordHash, name)
			assert.Equal(t, u.TokenVersion, now.TokenVersion, name)
			assert.False(t, now.Disabled, name)
		}
		assert.ErrorIs(t, rg.members.SetState(context.Background(), promoted.ID, true), core.ErrTenantRequired)
		assert.ErrorIs(t, rg.members.SetPassword(context.Background(), promoted.ID, "Another-Password-42"), core.ErrTenantRequired)
	})
}

// A member's sign-in is filed as a staff one is, with the site it was for. An
// address that is no member's is named by its digest alone, so the entry does
// not say that staff hold it.
func TestMemberSignIn_IsAudited(t *testing.T) {
	audit := &recordingAuditWriter{}
	compliance.RegisterAuditWriter(audit)
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.staff.host = auditOnlyHost{}
		u := rg.member(memberAddress)
		staff := rg.account("staff@example.com", memberTenant, "editor")
		last := func() compliance.AuditEntry {
			audit.mu.Lock()
			defer audit.mu.Unlock()
			require.NotEmpty(t, audit.entries)
			return audit.entries[len(audit.entries)-1]
		}

		rg.session(memberAddress)
		e := last()
		assert.Equal(t, "auth.login", e.Action)
		assert.Equal(t, u.ID.String(), e.ResourceID)
		assert.Equal(t, memberTenant, e.TenantID)
		assert.Equal(t, memberVisitor, e.IP)
		assert.Contains(t, e.AfterJSON, `"site":"`+memberSite+`"`)

		_, err := rg.signIn(staff.Email, tokenTestPassword)
		require.Error(t, err)
		e = last()
		assert.Equal(t, "auth.login.refused", e.Action)
		assert.Empty(t, e.ResourceID)
		assert.Contains(t, e.AfterJSON, `"subject_digest"`)
		assert.NotContains(t, e.AfterJSON, staff.Email)
	})
}

// A member confirms a sensitive action with their own password or code, in the
// request's own tenant alone, and a wrong answer counts as it does for staff.
func TestCheckStepUp_AnswersForAMember(t *testing.T) {
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		u := rg.member(memberAddress)
		claims := rg.claims(rg.session(memberAddress)).AuthClaims()
		require.Equal(t, memberSite, claims.MemberSite)
		request := func(tenant string) *http.Request {
			ctx := context.WithValue(in(tenant), core.ClaimsKey, claims)
			return httptest.NewRequest(http.MethodPost, "/api/v1/plugin-route", nil).WithContext(ctx)
		}
		assert.NoError(t, rg.staff.CheckStepUp(request(memberTenant), core.StepUpPassword, tokenTestPassword))
		assert.ErrorIs(t, rg.staff.CheckStepUp(request("globex"), core.StepUpPassword, tokenTestPassword), core.ErrStepUpUnavailable)
		assert.ErrorIs(t, rg.staff.CheckStepUp(request(memberTenant), core.StepUpCode, "123456"), core.ErrStepUpUnavailable, "no factor enrolled")
		rg.mfa.enroll(u.ID)
		assert.NoError(t, rg.staff.CheckStepUp(request(memberTenant), core.StepUpCode, rg.code()))
		for range rg.staff.MaxFailedAttempts {
			assert.ErrorIs(t, rg.staff.CheckStepUp(request(memberTenant), core.StepUpPassword, "wrong"), core.ErrStepUpRefused)
		}
		assert.ErrorIs(t, rg.staff.CheckStepUp(request(memberTenant), core.StepUpPassword, tokenTestPassword), core.ErrStepUpLocked)
	})
}

// memberHost records the member door the admin router hands it.
type memberHost struct {
	core.Host
	sessions core.MemberSessions
}

func (h *memberHost) SetMemberSessions(s core.MemberSessions) { h.sessions = s }

func TestAdminRouter_HandsTheHostItsMemberSessions(t *testing.T) {
	host := &memberHost{Host: auditOnlyHost{}}
	rg := newTokenRig(t, WithScalingHost(host), WithRefreshTokenStore(auth.NewRefreshTokenStore(auth.NewMemoryBackend(), "cms-test")))
	require.NotNil(t, host.sessions, "the admin router wired no member sessions")
	u, _, err := rg.users.CreateTenantLocal(context.Background(), memberTenant, memberAddress, "", []string{core.RoleSiteMember}, false)
	require.NoError(t, err)
	require.NoError(t, host.sessions.SetPassword(in(memberTenant), u.ID, "Another-Password-42"))
	s, err := host.sessions.SignIn(in(memberTenant), core.MemberDoor{
		Site: memberSite, Admit: func(context.Context, uuid.UUID) (bool, error) { return true, nil },
	}, memberAddress, "Another-Password-42")
	require.NoError(t, err)
	assert.NotEmpty(t, s.RefreshToken)
}

// A wrong password runs the same statements in the engine's own database for a
// member, a free address and a staff one. The rig keeps the lockout and the
// device records in memory, so what a sign-in waits for there is not covered.
func TestMemberSignIn_RunsTheSameStatementsForEveryAddress(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	eachProviderDialect(t, func(t *testing.T, pool db.DB) {
		log := &statementLog{DB: pool}
		rg := newMemberDoorRig(t, log)
		rg.member(memberAddress)
		rg.account("staff@example.com", memberTenant, "editor")
		ran := func(address string) []string {
			log.reset()
			_, err := rg.signIn(address, "not-the-password")
			require.Equal(t, core.ErrMemberRefused, err)
			return log.statements()
		}
		member := ran(memberAddress)
		require.NotEmpty(t, member)
		assert.Equal(t, member, ran("nobody@example.com"))
		assert.Equal(t, member, ran("staff@example.com"))
	})
}

// The CPU time behind an answer does not tell a member's address from a free
// one or from a staff one. The bound is on CPU time, where the password compare
// is, because a loaded runner moves the wall-clock medians of equal work more
// than 5 ms apart. The three are asked in turn, so a change in the host's own
// load reaches each alike.
func TestMemberSignIn_EnumerationTiming(t *testing.T) {
	if raceEnabled {
		t.Skip("times password compares, which the race detector slows past any bound")
	}
	eachMemberDialect(t, func(t *testing.T, rg *memberDoorRig) {
		rg.member(memberAddress)
		rg.account("staff@example.com", memberTenant, "editor")
		// The attempts must not lock the account, or the known address would
		// pay for a decoy like the other two.
		rg.staff.MaxFailedAttempts = 1000
		addresses := []string{memberAddress, "nobody@example.com", "staff@example.com"}
		const tries = 200
		spent := make(map[string][]time.Duration, len(addresses))
		took := make(map[string][]time.Duration, len(addresses))
		for i := range tries {
			for j := range addresses {
				address := addresses[(i+j)%len(addresses)]
				if i%accountAttemptCeiling == 0 {
					rg.lockouts.LockoutChecker = NewInMemoryLockout(0, 0)
				}
				var err error
				start := time.Now()
				spent[address] = append(spent[address], signInCost(t, func() { _, err = rg.signIn(address, "not-the-password") }))
				took[address] = append(took[address], time.Since(start))
				require.Equal(t, core.ErrMemberRefused, err)
			}
		}
		p50 := make([]time.Duration, len(addresses))
		for i, address := range addresses {
			p50[i] = median(spent[address])
			t.Logf("p50 %s: %v of CPU, %v by the clock", address, p50[i], median(took[address]))
		}
		assert.Less(t, slices.Max(p50)-slices.Min(p50), 5*time.Millisecond)
	})
}
