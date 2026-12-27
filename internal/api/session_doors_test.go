package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// enrolledAccounts reports a TOTP factor for the accounts enrolled in it.
type enrolledAccounts struct {
	fakeMFAStore
	enc string
	mu  sync.Mutex
	ids map[uuid.UUID]bool
}

func (s *enrolledAccounts) enroll(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids[id] = true
}

func (s *enrolledAccounts) IsEnabled(_ context.Context, id uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[id], nil
}

func (s *enrolledAccounts) GetEnabled(context.Context, uuid.UUID) (string, []string, error) {
	return s.enc, nil, nil
}

// doorRig is a tokenRig over any dialect, with every door that signs or
// accepts a session wired as a full install wires it.
type doorRig struct {
	*tokenRig
	members *fakeMemberships
	mfa     *enrolledAccounts
	totp    string
	host    *completerHost
}

func newDoorRig(t *testing.T, pool db.DB) *doorRig {
	t.Helper()
	cfg := testConfig()
	cfg.RefreshTokenTTL = 3600
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "LyEve", AccountName: "person@example.com"})
	require.NoError(t, err)
	enc, err := security.EncryptSecret(key.Secret(), cfg.JWTSecret)
	require.NoError(t, err)

	mfa := &enrolledAccounts{enc: enc, ids: map[uuid.UUID]bool{}}
	members := newFakeMemberships()
	host := &completerHost{Host: auditOnlyHost{}}
	tokens := newFakeAdminTokens(pool)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	admin, err := NewAdminRouter(pool, cfg,
		WithLifetime(testLifetime(t)),
		WithScalingHost(host),
		WithMFAStore(mfa),
		WithMembershipStore(members),
		WithAdminTokenStore(tokens),
		WithRefreshTokenStore(auth.NewRefreshTokenStore(auth.NewMemoryBackend(), "cms-test")),
		WithPluginRoutes([]plugin.PluginRoutes{{Name: "test-plugin", Routes: []plugin.RouteDecl{
			{Method: http.MethodGet, Pattern: "/api/admin/schemas", Group: plugin.GroupAdmin, Handler: ok, AdminGrant: core.AdminGrantSchemasRead},
		}}}))
	require.NoError(t, err)
	apiRouter, err := NewAPIRouter(pool, cfg, nil, WithLifetime(testLifetime(t)), WithMFAStore(mfa), WithMembershipStore(members))
	require.NoError(t, err)
	return &doorRig{
		tokenRig: &tokenRig{t: t, pool: pool, cfg: cfg, admin: admin, api: apiRouter, users: db.NewUserStore(pool), tokens: tokens},
		members:  members, mfa: mfa, totp: key.Secret(), host: host,
	}
}

// account creates a password account at home in the default tenant. Unlike
// user it signs no session, which a member-only account could not have.
func (rg *doorRig) account(roles ...string) *domain.User {
	rg.t.Helper()
	hash, err := auth.HashPassword("bcrypt", tokenTestPassword)
	require.NoError(rg.t, err)
	u, err := rg.users.Create(context.Background(), "person-"+uuid.NewString()[:8]+"@example.com", hash, roles, "default")
	require.NoError(rg.t, err)
	return u
}

// holdAtHome gives the account a membership at home, whose roles replace the
// row's in every session signed after it. A change of the row's own roles
// ends the account's sessions as well, so a door reached after one would
// refuse for that reason instead.
func (rg *doorRig) holdAtHome(id uuid.UUID, roles []string) {
	rg.t.Helper()
	_, err := rg.members.Grant(context.Background(), id, "default", roles)
	require.NoError(rg.t, err)
}

func (rg *doorRig) post(router http.Handler, path, remote string, body any) *httptest.ResponseRecorder {
	rg.t.Helper()
	return rg.do(tokenCall{method: http.MethodPost, path: path, body: body, remote: remote, router: router})
}

func (rg *doorRig) login(u *domain.User, password, remote string) *httptest.ResponseRecorder {
	rg.t.Helper()
	return rg.post(rg.admin, "/api/admin/auth/login", remote, map[string]string{"email": u.Email, "password": password})
}

func (rg *doorRig) token(u *domain.User, password, remote string) *httptest.ResponseRecorder {
	rg.t.Helper()
	return rg.post(rg.api, "/api/v1/auth/token", remote, map[string]string{"email": u.Email, "password": password})
}

func field(t *testing.T, rec *httptest.ResponseRecorder, name string) string {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	v, _ := out[name].(string)
	return v
}

// door takes a new account through one way in, with the given roles in place
// by the time the session would be signed or accepted, and returns the status
// and the session it got, empty for none.
type door struct {
	name string
	// staff is a role that passes the door, for a door only an admin passes.
	staff string
	// open runs the door. An earlier step a member could not take is run as
	// staff, and the account is given roles after it.
	open func(rg *doorRig, remote string, roles []string) (status int, session string)
}

func sessionDoors() []door {
	return []door{
		{"login", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			u := rg.account(roles...)
			rec := rg.login(u, tokenTestPassword, remote)
			return rec.Code, field(rg.t, rec, "token")
		}},
		{"login with a second factor", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			// A challenge is not a session, but it tells the caller the
			// password was right.
			u := rg.account(roles...)
			rg.mfa.enroll(u.ID)
			rec := rg.login(u, tokenTestPassword, remote)
			return rec.Code, field(rg.t, rec, "challenge_token")
		}},
		{"login under a home membership", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			u := rg.account("editor")
			rg.holdAtHome(u.ID, roles)
			rec := rg.login(u, tokenTestPassword, remote)
			return rec.Code, field(rg.t, rec, "token")
		}},
		{"content API token", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			u := rg.account(roles...)
			rec := rg.token(u, tokenTestPassword, remote)
			return rec.Code, field(rg.t, rec, "token")
		}},
		{"refresh", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			u := rg.account("editor")
			in := rg.login(u, tokenTestPassword, remote)
			require.Equal(rg.t, http.StatusOK, in.Code, in.Body.String())
			refresh := field(rg.t, in, "refresh_token")
			require.NotEmpty(rg.t, refresh)
			rg.holdAtHome(u.ID, roles)
			rec := rg.post(rg.admin, "/api/admin/auth/refresh", remote, map[string]string{"refresh_token": refresh})
			return rec.Code, field(rg.t, rec, "token")
		}},
		{"second factor code", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			u := rg.account("editor")
			challenge := rg.challenge(u, remote)
			rg.holdAtHome(u.ID, roles)
			code, err := totp.GenerateCode(rg.totp, time.Now())
			require.NoError(rg.t, err)
			rec := rg.post(rg.admin, "/api/admin/auth/mfa-verify", remote, map[string]string{"challenge_token": challenge, "code": code})
			return rec.Code, field(rg.t, rec, "token")
		}},
		{"second factor a plugin verified", "editor", func(rg *doorRig, remote string, roles []string) (int, string) {
			u := rg.account("editor")
			challenge := rg.challenge(u, remote)
			rg.holdAtHome(u.ID, roles)
			rg.host.mu.Lock()
			completer := rg.host.completer
			rg.host.mu.Unlock()
			session, err := completer.CompleteMFAChallenge(context.Background(), challenge)
			if err != nil {
				require.ErrorIs(rg.t, err, core.ErrMFAChallengeInvalid)
				return http.StatusUnauthorized, session
			}
			return http.StatusOK, session
		}},
		{"device sign-in", "admin", func(rg *doorRig, remote string, roles []string) (int, string) {
			u, session := rg.user("admin")
			started := rg.startDevice(remote)
			code, body := rg.decide(started.UserCode, "approve", session)
			require.Equal(rg.t, http.StatusOK, code, body)
			rg.holdAtHome(u.ID, roles)
			status, out := rg.pollDevice(started.DeviceCode, remote)
			if status != http.StatusOK {
				assert.Equal(rg.t, "access_denied", out["error"])
				status = http.StatusUnauthorized
			}
			token, _ := out["token"].(string)
			return status, token
		}},
		{"admin token of a demoted owner", "admin", func(rg *doorRig, _ string, roles []string) (int, string) {
			u, session := rg.user("admin")
			tok, _ := rg.issue(session, []string{core.AdminGrantSchemasRead}, nil)
			require.Equal(rg.t, http.StatusOK, rg.get("/api/admin/schemas", tok))
			rg.holdAtHome(u.ID, roles)
			status := rg.get("/api/admin/schemas", tok)
			if status == http.StatusOK {
				return status, tok
			}
			return status, ""
		}},
		{"trusted issuer", "editor", func(rg *doorRig, _ string, roles []string) (int, string) {
			iss := newTestIssuer(rg.t)
			policy := auth.IssuerPolicy{Issuer: iss.srv.URL, Tenant: "agency", DefaultRoles: roles}
			h := trustedIssuerAuth([]auth.IssuerPolicy{policy}, rg.users, nil)(requireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})))
			token := iss.sign(rg.t, map[string]any{"sub": "idp-" + uuid.NewString()})
			req := httptest.NewRequest(http.MethodGet, "/api/v1/content/posts", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				token = ""
			}
			return rec.Code, token
		}},
	}
}

// challenge signs u in by password and returns the challenge its second
// factor completes.
func (rg *doorRig) challenge(u *domain.User, remote string) string {
	rg.t.Helper()
	rg.mfa.enroll(u.ID)
	rec := rg.login(u, tokenTestPassword, remote)
	require.Equal(rg.t, http.StatusOK, rec.Code, rec.Body.String())
	challenge := field(rg.t, rec, "challenge_token")
	require.NotEmpty(rg.t, challenge)
	return challenge
}

// eachDoor runs fn at every door on every dialect the run covers, each door
// from an address of its own so the public rate limit never paces a case.
func eachDoor(t *testing.T, fn func(t *testing.T, rg *doorRig, d door, remote string)) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	eachProviderDialect(t, func(t *testing.T, pool db.DB) {
		rg := newDoorRig(t, pool)
		outer := rg.t
		for i, d := range sessionDoors() {
			t.Run(d.name, func(t *testing.T) {
				rg.t = t
				defer func() { rg.t = outer }()
				fn(t, rg, d, manyNetworks(i))
			})
		}
	})
}

// An account whose session would carry the site member role and nothing else
// gets none, through any door. A session of any role reaches every route open
// to a signed-in caller, so the refusal has to come before one exists.
func TestSessionDoors_RefuseAMemberOnlyAccount(t *testing.T) {
	eachDoor(t, func(t *testing.T, rg *doorRig, d door, remote string) {
		status, session := d.open(rg, remote, []string{core.RoleSiteMember})
		assert.Equal(t, http.StatusUnauthorized, status)
		assert.Empty(t, session)
	})
}

// A staff role beside the member role signs in as it does alone.
func TestSessionDoors_StaffWithTheMemberRoleStillSignIn(t *testing.T) {
	eachDoor(t, func(t *testing.T, rg *doorRig, d door, remote string) {
		status, session := d.open(rg, remote, []string{core.RoleSiteMember, d.staff})
		assert.Equal(t, http.StatusOK, status)
		assert.NotEmpty(t, session)
	})
}

// An install may already hold a custom role named member, and its accounts
// keep the doors any role opens.
func TestSessionDoors_ACustomRoleNamedMemberStillSignsIn(t *testing.T) {
	eachDoor(t, func(t *testing.T, rg *doorRig, d door, remote string) {
		if d.staff == "admin" {
			t.Skip("this door admits admins alone")
		}
		status, session := d.open(rg, remote, []string{"member"})
		assert.Equal(t, http.StatusOK, status)
		assert.NotEmpty(t, session)
	})
}

// A member-only account answers its right password as it answers a wrong one:
// the same status, the same body and one password compare each, so the
// password doors do not tell a caller which accounts are members.
func TestLogin_MemberOnlyAccountAnswersAsAWrongPassword(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	eachProviderDialect(t, func(t *testing.T, pool db.DB) {
		rg := newDoorRig(t, pool)
		doors := map[string]func(*domain.User, string, string) *httptest.ResponseRecorder{"login": rg.login, "token": rg.token}
		for name, open := range doors {
			member := rg.account(core.RoleSiteMember)
			const rounds = 10
			var right, wrong []time.Duration
			for i := range rounds {
				var good, bad *httptest.ResponseRecorder
				right = append(right, signInCost(t, func() { good = open(member, tokenTestPassword, manyNetworks(100+i)) }))
				wrong = append(wrong, signInCost(t, func() { bad = open(member, "not-the-password", manyNetworks(200+i)) }))
				require.Equal(t, http.StatusUnauthorized, bad.Code, name)
				require.Equal(t, bad.Code, good.Code, name)
				assert.Equal(t, withoutRequestID(t, bad), withoutRequestID(t, good), name)
				assert.Empty(t, good.Result().Cookies(), name)
			}
			ratio := float64(median(right)) / float64(median(wrong))
			assert.True(t, ratio >= 0.5 && ratio <= 2.0, "%s: the right password costs %.2f of a wrong one", name, ratio)
		}
	})
}

// withoutRequestID is a response body with the one field every request
// changes left out.
func withoutRequestID(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	delete(out, "request_id")
	return out
}

// lostAccounts is an account store that finds an account by email and then
// answers every read by id with err.
type lostAccounts struct {
	*db.UserStore
	err error
}

func (s lostAccounts) GetByID(context.Context, uuid.UUID) (*domain.User, error) { return nil, s.err }

// A second factor signs a session only for an account it can read. The
// challenge's own roles are never signed in its place: a plugin signs one from
// the account's row, so it can hold the site member role alone, and an account
// may have been demoted, disabled or deleted since.
func TestSessionDoors_ASecondFactorNeedsTheLiveAccount(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	eachProviderDialect(t, func(t *testing.T, pool db.DB) {
		rg := newDoorRig(t, pool)
		for _, tc := range []struct {
			name   string
			roles  []string
			err    error
			status int
		}{
			{"a member while the store is down", []string{core.RoleSiteMember}, errors.New("driver: connection refused"), http.StatusServiceUnavailable},
			{"an editor while the store is down", []string{"editor"}, errors.New("driver: connection refused"), http.StatusServiceUnavailable},
			{"a deleted editor", []string{"editor"}, nil, http.StatusUnauthorized},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rg.t = t
				u := rg.account(tc.roles...)
				rg.mfa.enroll(u.ID)
				users := userStore(rg.users)
				if tc.err != nil {
					users = lostAccounts{UserStore: rg.users, err: tc.err}
				} else {
					require.NoError(t, rg.users.Delete(context.Background(), u.ID))
				}
				h := NewAuthHandler(users, rg.mfa, pool, rg.cfg.JWTSecret, 3600, false)

				challenge, err := auth.SignChallenge(rg.cfg.JWTSecret, u.ID, u.Email, u.Roles, "default")
				require.NoError(t, err)
				code, err := totp.GenerateCode(rg.totp, time.Now())
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/api/admin/auth/mfa-verify", strings.NewReader(makeMFAVerifyBody(challenge, code)))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.MFAVerify(rec, req)

				assert.Equal(t, tc.status, rec.Code, rec.Body.String())
				assert.Empty(t, field(t, rec, "token"))
				assert.Empty(t, rec.Result().Cookies())
				assert.NotContains(t, rec.Body.String(), "driver:")
			})
		}
	})
}
