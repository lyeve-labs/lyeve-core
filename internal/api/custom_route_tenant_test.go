package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

const (
	pathTenantA        = "tenant_a"
	pathTenantB        = "tenant_b"
	pathTenantArchived = "tenant_archived"
	pathTenantHostB    = "b.tenants.test"
	pathDeniedAddr     = "203.0.113.9"
	pathOtherAddr      = "198.51.100.4"
)

// tenantPaths claims paths for a tenant, the way a flow claims its custom
// path, and answers with the tenant the request ran in.
type tenantPaths map[string]string

func (p tenantPaths) CustomRoute(r *http.Request) (http.Handler, string) {
	tenant, ok := p[r.URL.Path]
	if !ok {
		return nil, ""
	}
	return answerTenant, tenant
}

var answerTenant = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Test-Tenant", core.TenantIDFromCtx(r.Context()))
	w.WriteHeader(http.StatusAccepted)
})

// pathTenantRouter is the content API of a multi-tenant install. Its host
// resolver maps one host to tenant B, a plugin middleware refuses one address
// for tenant A the way a tenant's IP deny rule does, and one tenant is
// archived. A public route carries its flow's tenant in its path.
func pathTenantRouter(t *testing.T) http.Handler {
	t.Helper()
	cfg := testConfig()
	cfg.MultiTenant = true

	hostRouting := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == pathTenantHostB {
				r = r.WithContext(core.WithTenantID(r.Context(), pathTenantB))
			}
			next.ServeHTTP(w, r)
		})
	}
	denyRule := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if core.TenantIDFromCtx(r.Context()) == pathTenantA && strings.HasPrefix(r.RemoteAddr, pathDeniedAddr+":") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	flowTenants := map[string]string{"a1": pathTenantA, "z9": pathTenantArchived}
	var decls []core.RouteDecl
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		decls = append(decls, core.RouteDecl{
			Method: m, Pattern: "/api/v1/flows/p/{flow_id}", Handler: answerTenant,
			Group: core.GroupPublic, SelfScoping: true,
			TenantOf: func(r *http.Request) (string, error) {
				return flowTenants[chi.URLParam(r, "flow_id")], nil
			},
		})
	}
	routes := []plugin.PluginRoutes{{Name: "probe", Routes: decls}}
	r, err := NewAPIRouter(&fakeDB{engine: "postgres"}, cfg, nil,
		WithLifetime(testLifetime(t)),
		WithPreAuthMiddleware(hostRouting),
		WithMiddleware(denyRule),
		WithAPIKeyAuth(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-API-Key") == "key-tenant-b" {
					claims := &core.AuthClaims{UserID: "key-b", TenantID: pathTenantB, Roles: []string{"editor"}, Scopes: []string{"*:*"}, IsAPIKey: true}
					r = r.WithContext(context.WithValue(r.Context(), core.ClaimsKey, claims))
				}
				next.ServeHTTP(w, r)
			})
		}),
		WithPluginRoutes(routes),
		WithArchivedChecker(func(_ context.Context, slug string) (bool, bool) { return slug == pathTenantArchived, true }),
		WithCustomRoutes(tenantPaths{
			"/hooks/order":        pathTenantA,
			"/api/v1/orders/sync": pathTenantA,
			"/hooks/archived":     pathTenantArchived,
			"/hooks/nobody":       "",
		}),
	)
	require.NoError(t, err)
	return r
}

func sendFrom(h http.Handler, addr, method, path, host string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = addr + ":40000"
	if host != "" {
		req.Host = host
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A tenant's deny rule is a plugin middleware that reads the request's
// tenant, so it refuses a path the tenant's flow claimed only when the path
// runs in that tenant's chain.
func TestCustomRoutes_ATenantsDenyRuleRefusesItsOwnPaths(t *testing.T) {
	r := pathTenantRouter(t)
	for _, path := range []string{"/hooks/order", "/api/v1/orders/sync", "/api/v1/flows/p/a1"} {
		rec := sendFrom(r, pathDeniedAddr, http.MethodPost, path, "")
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s from a denied address", path)

		rec = sendFrom(r, pathOtherAddr, http.MethodGet, path, "")
		assert.Equal(t, http.StatusAccepted, rec.Code, "%s from another address", path)
		assert.Equal(t, pathTenantA, rec.Header().Get("X-Test-Tenant"), "%s runs in the tenant its path names", path)
	}
}

// A path that runs work in an archived tenant is refused for every method,
// a GET included: the plugin's work there writes whatever the method says.
func TestCustomRoutes_AnArchivedTenantsPathsRefuseEveryMethod(t *testing.T) {
	r := pathTenantRouter(t)
	for _, path := range []string{"/hooks/archived", "/api/v1/flows/p/z9"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			rec := sendFrom(r, pathOtherAddr, method, path, "")
			assert.Equal(t, http.StatusLocked, rec.Code, "%s %s", method, path)
		}
	}
	rec := sendFrom(r, pathOtherAddr, http.MethodGet, "/api/v1/flows/p/a1", "")
	assert.Equal(t, http.StatusAccepted, rec.Code, "a live tenant's GET still runs")
}

// A host that names no tenant runs a path in the tenant the path names, and
// a host that names another tenant is not served it.
func TestCustomRoutes_APathRunsInItsOwnTenantAndNeverAnothersHost(t *testing.T) {
	r := pathTenantRouter(t)
	for _, path := range []string{"/hooks/order", "/api/v1/orders/sync", "/api/v1/flows/p/a1"} {
		rec := sendFrom(r, pathOtherAddr, http.MethodGet, path, pathTenantHostB)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s on tenant B's host", path)
		assert.Empty(t, rec.Header().Get("X-Test-Tenant"), path)
	}
	rec := sendFrom(r, pathOtherAddr, http.MethodGet, "/hooks/nobody", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "a path that names no tenant is not served")
	rec = sendFrom(r, pathOtherAddr, http.MethodGet, "/api/v1/flows/p/unknown", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "a route that finds no tenant for the request is not served")
}

// A credential names its own tenant during tenant resolution. A caller
// holding one for another tenant would pass that tenant's controls, so a
// route that named its tenant refuses it rather than run in its own.
func TestCustomRoutes_ACredentialForAnotherTenantIsNotServedARouteThatNamesItsTenant(t *testing.T) {
	r := pathTenantRouter(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/flows/p/a1", nil)
	req.RemoteAddr = pathDeniedAddr + ":40000"
	req.Header.Set("X-API-Key", "key-tenant-b")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Header().Get("X-Test-Tenant"))
}
