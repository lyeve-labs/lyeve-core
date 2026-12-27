package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

func signMember(t *testing.T, user uuid.UUID, tenant, site string, version int) string {
	t.Helper()
	token, err := auth.SignMember(testConfig().JWTSecret, 900, user, tenant, site, version, time.Now())
	require.NoError(t, err)
	return token
}

// whoami answers the caller a handler sees, and the tenant it runs in.
func whoami(w http.ResponseWriter, r *http.Request) {
	out := map[string]string{"tenant": core.TenantIDFromCtx(r.Context())}
	if c := core.GetClaims(r.Context()); c != nil {
		out["user"], out["site"], out["roles"] = c.UserID, c.MemberSite, strings.Join(c.Roles, ",")
	}
	_ = json.NewEncoder(w).Encode(out)
}

// memberTestRoutes has a plugin route of every group, and one that takes a
// member's token.
func memberTestRoutes() []plugin.PluginRoutes {
	h := http.HandlerFunc(whoami)
	return []plugin.PluginRoutes{{Name: "test-plugin", Routes: []plugin.RouteDecl{
		{Method: http.MethodPost, Pattern: "/api/v1/test-plugin/members/{id}", Group: plugin.GroupAuth, Handler: h, Members: true},
		{Method: http.MethodGet, Pattern: "/api/v1/test-plugin/members/{id}", Group: plugin.GroupAuth, Handler: h},
		{Method: http.MethodGet, Pattern: "/api/v1/test-plugin/open", Group: plugin.GroupPublic, Handler: h},
		{Method: http.MethodGet, Pattern: "/api/v1/test-plugin/staff", Group: plugin.GroupAdmin, Handler: h},
		{Method: http.MethodGet, Pattern: "/api/admin/test-plugin/open", Group: plugin.GroupPublic, Handler: h},
		{Method: http.MethodGet, Pattern: "/api/admin/test-plugin/any", Group: plugin.GroupAuth, Handler: h},
	}}}
}

func TestMemberToken_OnlyDeclaredRoutesAnswer(t *testing.T) {
	member := signMember(t, uuid.New(), "default", "site-1", 0)
	key := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if core.GetClaims(r.Context()) == nil && r.Header.Get("X-API-Key") != "" {
				r = r.WithContext(context.WithValue(r.Context(), core.ClaimsKey, &core.AuthClaims{Roles: []string{"admin"}, IsAPIKey: true, TenantID: "default"}))
			}
			next.ServeHTTP(w, r)
		})
	}
	// seen records what a plugin middleware meets.
	var seen []*core.AuthClaims
	spy := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, core.GetClaims(r.Context()))
			next.ServeHTTP(w, r)
		})
	}
	opts := func() []RouterOption {
		return []RouterOption{WithLifetime(testLifetime(t)), WithPluginRoutes(memberTestRoutes()), WithAPIKeyAuth(key),
			WithMiddleware(spy), WithHealthProbes(NewProbeRegistry())}
	}
	pool := &fakeDB{engine: "postgres"}
	admin, err := NewAdminRouter(pool, testConfig(), opts()...)
	require.NoError(t, err)
	content, err := NewAPIRouter(pool, testConfig(), nil, opts()...)
	require.NoError(t, err)

	open := append([]string{"POST /api/v1/test-plugin/members/{id}"}, EngineMemberRoutes...)
	for name, router := range map[string]http.Handler{
		"admin": admin, "content": content, "stateless": NewStatelessRouter(testConfig(), StatelessMode{}, opts()...),
	} {
		t.Run(name, func(t *testing.T) {
			routes, opened := 0, 0
			require.NoError(t, chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
				if method == http.MethodOptions {
					// A preflight is answered ahead of routing and carries no
					// credential.
					return nil
				}
				routes++
				path := strings.NewReplacer("{id}", uuid.NewString(), "{rev_id}", uuid.NewString()).Replace(route)
				path = strings.NewReplacer("{", "", "}", "", "*", "x").Replace(path)
				for _, header := range []string{"", "X-API-Key"} {
					seen = nil
					r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("Authorization", "Bearer "+member)
					if header != "" {
						r.Header.Set(header, "a-staff-key")
					}
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, r)
					if name == "content" && slices.Contains(open, method+" "+route) {
						assert.NotContains(t, rec.Body.String(), msgMemberTokenRefused, "%s %s", method, route)
						opened++
						continue
					}
					assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s: %s", method, route, rec.Body.String())
					assert.Empty(t, seen, "%s %s reached a middleware", method, route)
				}
				return nil
			}))
			assert.Greater(t, routes, 5)
			if name == "content" {
				assert.Equal(t, 2*len(open), opened, "every route on the list is served")
			}
		})
	}
}

// A session cookie never carries a member: the site's server holds the token
// and sends it as a bearer token.
func TestMemberToken_InASessionCookieIsNoCredential(t *testing.T) {
	router, err := NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, WithLifetime(testLifetime(t)), WithPluginRoutes(memberTestRoutes()))
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/content/notes", nil)
	r.AddCookie(&http.Cookie{Name: security.SessionCookieNameInsecure, Value: signMember(t, uuid.New(), "default", "site-1", 0)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, r)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAPIRouter_RefusesAMisplacedMembersDeclaration(t *testing.T) {
	h := http.HandlerFunc(whoami)
	for name, rd := range map[string]plugin.RouteDecl{
		"public":             {Method: http.MethodPost, Pattern: "/api/v1/x", Group: plugin.GroupPublic},
		"admin":              {Method: http.MethodPost, Pattern: "/api/v1/x", Group: plugin.GroupAdmin},
		"super admin":        {Method: http.MethodPost, Pattern: "/api/v1/x", Group: plugin.GroupSuperAdmin},
		"an unknown group":   {Method: http.MethodPost, Pattern: "/api/v1/x", Group: "members"},
		"the admin API":      {Method: http.MethodPost, Pattern: "/api/admin/x", Group: plugin.GroupAuth},
		"an engine route":    {Method: http.MethodGet, Pattern: "/api/v1/content/{type}/stream", Group: plugin.GroupAuth},
		"a listed one again": {Method: http.MethodGet, Pattern: "/api/v1/content/{schema}", Group: plugin.GroupAuth},
	} {
		t.Run(name, func(t *testing.T) {
			rd.Members, rd.Handler = true, h
			_, err := NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, WithLifetime(testLifetime(t)),
				WithPluginRoutes([]plugin.PluginRoutes{{Name: "bad-plugin", Routes: []plugin.RouteDecl{rd}}}))
			require.ErrorContains(t, err, "bad-plugin: route "+rd.Method+" "+rd.Pattern+" declares Members")
		})
	}
}

func TestMemberToken_EndsWithTheTokenVersion(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	pool := testdb.Postgres(t)
	host := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(core.WithTenantID(r.Context(), "the-hosts-tenant")))
		})
	}
	var seen *core.AuthClaims
	spy := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = core.GetClaims(r.Context())
			next.ServeHTTP(w, r)
		})
	}
	cfg := testConfig()
	cfg.MultiTenant = true
	content, err := NewAPIRouter(pool, cfg, nil, WithLifetime(testLifetime(t)), WithPluginRoutes(memberTestRoutes()),
		WithPreAuthMiddleware(host), WithMiddleware(spy))
	require.NoError(t, err)
	rg := &tokenRig{t: t, pool: pool, cfg: cfg, api: content}
	users := newDoorRig(t, pool)
	u := users.account(core.RoleSiteMember)
	token := signMember(t, u.ID, "acme", "site-1", u.TokenVersion)
	call := func(header map[string]string) *httptest.ResponseRecorder {
		return rg.do(tokenCall{method: http.MethodPost, path: "/api/v1/test-plugin/members/1", bearer: token, body: map[string]any{}, header: header, router: content})
	}

	rec := call(map[string]string{"X-Tenant-ID": "elsewhere"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"tenant":"acme","user":"`+u.ID.String()+`","site":"site-1","roles":"site_member"}`, rec.Body.String(),
		"the tenant comes from the token, not from the host or a header")
	require.NotNil(t, seen)

	rec = call(map[string]string{"Cookie": security.SessionCookieNameInsecure + "=x"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "a request that carries a session cookie needs the CSRF token, as a staff bearer does")

	require.NoError(t, users.users.BumpTokenVersion(context.Background(), u.ID))
	rec = call(nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	assert.Nil(t, seen, "a plugin middleware saw a member whose session had ended")
}

// A member token issued before the account was granted a staff role in any
// tenant is refused from the grant on, ahead of every plugin middleware.
func TestMemberToken_EndsWithAStaffRoleInAnyTenant(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	eachProviderDialect(t, func(t *testing.T, pool db.DB) {
		homes := newFakeMemberships()
		var seen *core.AuthClaims
		spy := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = core.GetClaims(r.Context())
				next.ServeHTTP(w, r)
			})
		}
		router := func(members core.MembershipReader) http.Handler {
			h, err := NewAPIRouter(pool, testConfig(), nil, WithLifetime(testLifetime(t)), WithPluginRoutes(memberTestRoutes()),
				WithMembershipStore(members), WithMiddleware(spy))
			require.NoError(t, err)
			return h
		}
		content := router(homes)
		u := newDoorRig(t, pool).account(core.RoleSiteMember)
		token := signMember(t, u.ID, "acme", "site-1", u.TokenVersion)
		call := func(h http.Handler) *httptest.ResponseRecorder {
			rg := &tokenRig{t: t, pool: pool, cfg: testConfig(), api: h}
			seen = nil
			return rg.do(tokenCall{method: http.MethodPost, path: "/api/v1/test-plugin/members/1", bearer: token, body: map[string]any{}, router: h})
		}
		grant := func(tenant string, roles ...string) {
			_, err := homes.Grant(context.Background(), u.ID, tenant, roles)
			require.NoError(t, err)
		}

		grant("globex", core.RoleSiteMember)
		rec := call(content)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		for _, tenant := range []string{"globex", "acme"} {
			grant(tenant, "editor")
			rec = call(content)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s: %s", tenant, rec.Body.String())
			assert.Nil(t, seen, "%s: a plugin middleware saw the member", tenant)
			require.NoError(t, homes.Revoke(context.Background(), u.ID, tenant))
		}

		rec = call(router(unlistedMemberships{homes}))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "driver")
	})
}
