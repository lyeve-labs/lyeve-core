package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// tenantOf is the tenant the last entry for url was filed under.
func (s *memorySink) tenantOf(t *testing.T, url string) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.entries) - 1; i >= 0; i-- {
		if s.entries[i].URL == url {
			return s.entries[i].TenantID
		}
	}
	t.Fatalf("nothing was captured for %s; the request itself must be recorded", url)
	return ""
}

// askedPolicy keeps every request and records the tenant it was asked about.
type askedPolicy struct{ tenants []string }

func (p *askedPolicy) CaptureFor(tenant, _, _ string) (time.Duration, bool) {
	p.tenants = append(p.tenants, tenant)
	return 0, true
}

func captureTenantRig(t *testing.T, multiTenant bool, sink *memorySink, policy core.CapturePolicy, opts ...RouterOption) *tokenRig {
	t.Helper()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return newConfiguredTokenRig(t, func(cfg *config.Config) { cfg.MultiTenant = multiTenant }, append([]RouterOption{
		WithRequestCapture(sink), WithCapturePolicy(policy), WithMiddleware(refuseMarked),
		WithTenantValidator(func(_ context.Context, slug string) bool { return slug == "tenant_a" || slug == "default" }),
		WithOwnerRoutes("probe", []core.RouteDecl{
			{Method: http.MethodGet, Pattern: "/api/admin/probe/members/{slug}", Group: plugin.GroupSuperAdmin, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/admin/probe/quotas/{tenantID}", Group: plugin.GroupAdmin, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/admin/probe/tenant/{id}", Group: plugin.GroupAdmin, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/admin/tenants/{id:[a-z_]+}/probe/{rid}", Group: plugin.GroupAdmin, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/admin/probe/keys/{id}", Group: plugin.GroupAdmin, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/admin/probe/rows", Group: plugin.GroupAdmin, Handler: ok},
		}),
	}, opts...)...)
}

// Every admin of a tenant reads the captures filed under it, URL included. A
// super admin's call about another tenant is filed under none, and their work
// in the tenant itself stays there, because its capture rules and its replays
// depend on it.
func TestRequestCapture_SuperAdminCallAboutAnotherTenantIsFiledUnderNone(t *testing.T) {
	sink, policy := &memorySink{}, &askedPolicy{}
	rg := captureTenantRig(t, true, sink, policy)
	_, super := rg.userIn("tenant_a", "super_admin")
	_, admin := rg.userIn("tenant_a", "admin")

	for _, c := range []struct {
		name, session, path string
		refused             bool
		want                string
	}{
		{"declared for super admins", super, "/api/admin/probe/members/tenant_b", false, ""},
		{"refused before routing", super, "/api/admin/probe/members/tenant_c", true, ""},
		{"the engine's own for super admins", super, "/api/admin/users", false, ""},
		{"the engine's own that tells a super admin more", super, "/api/admin/pool/health", false, ""},
		{"another tenant one slash off its route", super, "/api/admin/probe/members/tenant_b/", false, ""},
		{"a tenant admin one slash off a route", admin, "/api/admin/probe/rows/", false, "tenant_a"},
		{"another tenant in the path", super, "/api/admin/probe/quotas/tenant_b", false, ""},
		{"another tenant as an id", super, "/api/admin/probe/tenant/tenant_b", false, ""},
		{"another tenant as an id further up", super, "/api/admin/tenants/tenant_b/probe/7", false, ""},
		{"another tenant in the query", super, "/api/admin/probe/rows?tenant_id=tenant_b", false, ""},
		{"another tenant in the short query", super, "/api/admin/probe/rows?tenant=tenant_b", false, ""},
		{"every tenant", super, "/api/admin/probe/rows?tenant_id=*", false, ""},
		{"its own tenant in the path", super, "/api/admin/probe/quotas/tenant_a", false, "tenant_a"},
		{"its own tenant as an id", super, "/api/admin/tenants/tenant_a/probe/7", false, "tenant_a"},
		{"an id that names no tenant", super, "/api/admin/probe/keys/tenant_b", false, "tenant_a"},
		{"its own tenant in the query", super, "/api/admin/probe/rows?tenant_id=tenant_a", false, "tenant_a"},
		{"an empty name", super, "/api/admin/probe/rows?tenant_id=", false, "tenant_a"},
		{"no tenant named", super, "/api/admin/probe/rows", false, "tenant_a"},
		{"a tenant admin names another", admin, "/api/admin/probe/rows?tenant_id=tenant_d", false, "tenant_a"},
		{"a tenant admin tries a super admin route", admin, "/api/admin/probe/members/tenant_d", false, "tenant_a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A super admin works in the tenant they name here. An admin's
			// tenant comes from the session, and this names the same one.
			header := map[string]string{"X-Tenant-ID": "tenant_a"}
			if c.refused {
				header["X-Refuse"] = "1"
			}
			policy.tenants = nil
			rg.do(tokenCall{method: http.MethodGet, path: c.path, bearer: c.session, header: header})
			assert.Equal(t, c.want, sink.tenantOf(t, c.path))
			assert.Equal(t, []string{"tenant_a"}, policy.tenants, "the policy decides by the tenant the request ran in")
		})
	}
}

// The content API captures through the same rule.
func TestRequestCapture_APIRouterFilesACallAboutAnotherTenantUnderNone(t *testing.T) {
	sink := &memorySink{}
	rg := captureTenantRig(t, true, sink, nil)
	_, super := rg.userIn(pathTenantA, "super_admin")
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	api, err := NewAPIRouter(rg.pool, rg.cfg, nil, WithLifetime(testLifetime(t)), WithRequestCapture(sink),
		WithTenantValidator(func(_ context.Context, slug string) bool { return slug == pathTenantA }),
		WithOwnerRoutes("probe", []core.RouteDecl{
			{Method: http.MethodGet, Pattern: "/api/v1/probe/platform", Group: plugin.GroupSuperAdmin, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/v1/probe/rows", Group: plugin.GroupAuth, Handler: ok},
		}))
	require.NoError(t, err)
	for path, want := range map[string]string{
		"/api/v1/probe/platform":                "",
		"/api/v1/probe/rows?tenant_id=tenant_b": "",
		"/api/v1/probe/rows":                    pathTenantA,
	} {
		rec := rg.do(tokenCall{method: http.MethodGet, path: path, bearer: super, router: api, header: map[string]string{"X-Tenant-ID": pathTenantA}})
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", path, rec.Body.String())
		assert.Equal(t, want, sink.tenantOf(t, path), path)
	}
}

// With one tenant there is no other to protect, and a capture with no tenant
// cannot be replayed, so everything stays under the tenant.
func TestRequestCapture_OneTenantKeepsASuperAdminsCalls(t *testing.T) {
	sink := &memorySink{}
	rg := captureTenantRig(t, false, sink, &askedPolicy{})
	_, super := rg.user("super_admin")
	for _, path := range []string{"/api/admin/probe/members/tenant_b", "/api/admin/users", "/api/admin/probe/rows?tenant_id=tenant_b"} {
		rg.do(tokenCall{method: http.MethodGet, path: path, bearer: super})
		assert.Equal(t, "default", sink.tenantOf(t, path), path)
	}
}

// An install can hold several tenants with MULTI_TENANT unset, and a super admin
// still works in each of them. The default tenant has no row there, so one row
// of another name already makes two. A list that cannot be read counts as
// several.
func TestRequestCapture_ListsTheTenantsWithoutTheSetting(t *testing.T) {
	const crossing, own = "/api/admin/users", "/api/admin/probe/rows"
	for _, c := range []struct {
		name  string
		slugs []string
		err   error
		want  string
	}{
		{"one added beside the default, which has no row", []string{"acme"}, nil, ""},
		{"the default has a row too", []string{"acme", "default"}, nil, ""},
		{"the default alone", []string{"default"}, nil, "default"},
		{"no row", nil, nil, "default"},
		{"the list fails", nil, errors.New("the database is away"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			read := 0
			slugs := WithTenantSlugs(func(ctx context.Context) ([]string, error) {
				read++
				assert.Empty(t, core.TenantIDFromCtx(ctx), "a warning about the list belongs to no tenant")
				return c.slugs, c.err
			})
			sink := &memorySink{}
			rg := captureTenantRig(t, false, sink, nil, slugs)
			_, super := rg.userIn("default", "super_admin")
			_, admin := rg.userIn("default", "admin")

			rg.do(tokenCall{method: http.MethodGet, path: own, bearer: super})
			rg.do(tokenCall{method: http.MethodGet, path: own, bearer: admin})
			assert.Equal(t, "default", sink.tenantOf(t, own))
			assert.Zero(t, read, "a call about its own tenant is not worth a query")

			rg.do(tokenCall{method: http.MethodGet, path: crossing, bearer: super})
			assert.Equal(t, c.want, sink.tenantOf(t, crossing))

			ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			api, err := NewAPIRouter(rg.pool, rg.cfg, nil, WithLifetime(testLifetime(t)), WithRequestCapture(sink), slugs,
				WithOwnerRoutes("probe", []core.RouteDecl{
					{Method: http.MethodGet, Pattern: "/api/v1/probe/platform", Group: plugin.GroupSuperAdmin, Handler: ok},
				}))
			require.NoError(t, err)
			rg.do(tokenCall{method: http.MethodGet, path: "/api/v1/probe/platform", bearer: super, router: api})
			assert.Equal(t, c.want, sink.tenantOf(t, "/api/v1/probe/platform"))
			assert.Equal(t, 2, read)
		})
	}
}

// A super admin who works in an added tenant proves that the install holds
// several, whether the list has a row for it or not.
func TestRequestCapture_AnAddedTenantNeedsNoList(t *testing.T) {
	sink := &memorySink{}
	rg := captureTenantRig(t, false, sink, nil, WithTenantSlugs(func(context.Context) ([]string, error) {
		t.Error("the tenant the request ran in already answers")
		return nil, nil
	}))
	_, super := rg.userIn("tenant_a", "super_admin")
	for path, want := range map[string]string{"/api/admin/users": "", "/api/admin/probe/rows": "tenant_a"} {
		rg.do(tokenCall{method: http.MethodGet, path: path, bearer: super, header: map[string]string{"X-Tenant-ID": "tenant_a"}})
		assert.Equal(t, want, sink.tenantOf(t, path), path)
	}
}

// A client that hangs up cancels the request, and its capture is filed after.
func TestCrossTenantCall_ListsTheTenantsOfACanceledRequest(t *testing.T) {
	about := crossTenantCall(false, func(ctx context.Context) ([]string, error) { return nil, ctx.Err() }, chi.NewRouter(), nil)
	ctx, super := apimw.WithSuperAdminSlot(t.Context())
	super.Store(true)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/admin/nowhere", nil)
	assert.False(t, about(r, "default"), "the default tenant alone has no other to protect")
}

// The list capture reads names exactly the engine routes an admin is refused
// for their role. A route left off it leaves a super admin's call where every
// admin of the tenant reads it.
func TestEngineSuperAdminRoutes_MatchTheRoleGates(t *testing.T) {
	rg := newTokenRig(t)
	_, session := rg.user("admin")
	listed := map[string]bool{}
	for _, key := range engineSuperAdminRoutes {
		listed[normalizeRoutePattern(key)] = true
	}
	owned := engineOwnedRoutes(adminPathPrefix)
	require.Contains(t, owned, poolHealthRoute, "the engine serves no such route")
	for key := range listed {
		require.Contains(t, owned, key, "the engine serves no such route")
	}
	for key := range owned {
		method, pattern, _ := strings.Cut(key, " ")
		if pattern == "/api/admin/auth/logout" {
			continue // it ends the session the other calls use
		}
		rec := rg.do(tokenCall{method: method, path: strings.ReplaceAll(pattern, "{}", uuid.NewString()), bearer: session})
		gated := rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "insufficient permissions")
		assert.Equal(t, gated, listed[key], "%s answered %d: %s", key, rec.Code, rec.Body.String())
	}
	rec := rg.do(tokenCall{method: http.MethodGet, path: pprofPrefix + "heap", bearer: session})
	assert.Equal(t, http.StatusForbidden, rec.Code, "the pprof routes are a super admin's")
}
