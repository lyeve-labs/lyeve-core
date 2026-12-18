package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// A plugin may name the tenant a public path belongs to: a custom path its
// provider claimed, or a declared route that carries its tenant, such as a
// flow's public URL. The request then passes the tenant chain in that tenant
// and not in the one its host names, because the controls a tenant set for
// itself (its deny list, rate rules, quota and archived state) are read from
// the request's tenant.

// tenantChain is the tenant-scoped part of a router's chain, from tenant
// resolution on, which a custom path passes before its handler. The router
// fills it while it is built, before it serves a request.
type tenantChain struct {
	mws []func(http.Handler) http.Handler
}

func (c *tenantChain) then(h http.Handler) http.Handler {
	return chi.Chain(c.mws...).Handler(h)
}

type pathTenantKey struct{}

// withPathTenant puts tenant on req as the tenant its path belongs to, ahead
// of tenant resolution, and marks it as a request that writes whatever its
// method. It reports false when tenant is empty or the host names another
// tenant. A tenant the host resolver picked because the install has only one
// is no host's, so it gives way.
func withPathTenant(req *http.Request, tenant string) (*http.Request, bool) {
	ctx := req.Context()
	if tenant == "" {
		return req, false
	}
	if host := core.TenantIDFromCtx(ctx); host != "" && host != tenant && !core.IsFallbackTenant(ctx) {
		return req, false
	}
	ctx = core.WithTenantID(ctx, tenant)
	ctx = context.WithValue(ctx, pathTenantKey{}, tenant)
	return req.WithContext(apimw.WithWritesOnEveryMethod(ctx)), true
}

// serveCustomRoute answers req from the provider, in the tenant the provider
// names and through chain. It reports false when the provider serves nothing
// at this path for this request.
func serveCustomRoute(w http.ResponseWriter, req *http.Request, p core.CustomRouteProvider, chain *tenantChain) bool {
	h, tenant := p.CustomRoute(req)
	if h == nil {
		return false
	}
	req, ok := withPathTenant(req, tenant)
	if !ok {
		return false
	}
	chain.then(h).ServeHTTP(w, req)
	return true
}

// tenantOfRoutes indexes the public self-scoping routes that name their
// tenant, by method and pattern. TenantOf on any other route is ignored.
func tenantOfRoutes(sets []plugin.PluginRoutes) map[string]func(*http.Request) (string, error) {
	out := map[string]func(*http.Request) (string, error){}
	for _, set := range sets {
		for _, d := range set.Routes {
			if d.TenantOf != nil && d.SelfScoping && d.Group == core.GroupPublic {
				out[strings.ToUpper(d.Method)+" "+d.Pattern] = d.TenantOf
			}
		}
	}
	return out
}

// routeTenantsFirst names the tenant of a request to a route under prefix
// that declared TenantOf, before the prefix's chain resolves one from the
// host or a credential.
func routeTenantsFirst(sub chi.Routes, prefix string, routes map[string]func(*http.Request) (string, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if len(routes) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			rctx := chi.NewRouteContext()
			tenantOf := routes[req.Method+" "+prefix+sub.Find(rctx, req.Method, routePath(req))]
			if tenantOf == nil {
				next.ServeHTTP(w, req)
				return
			}
			tenant, err := tenantOf(req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))
			if err != nil {
				httpx.ErrorReq(w, req, httpx.StoreStatusFor(err), "The request could not be served, try again shortly.")
				return
			}
			named, ok := withPathTenant(req, tenant)
			if !ok {
				notFound(w, req)
				return
			}
			next.ServeHTTP(w, named)
		})
	}
}

// requirePathTenant holds a route that declared TenantOf to the tenant its
// path named. A credential names its own tenant during tenant resolution, so
// a caller holding one for another tenant would otherwise pass that tenant's
// controls and reach this tenant's handler.
func requirePathTenant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		named, _ := req.Context().Value(pathTenantKey{}).(string)
		if named == "" || named != core.TenantIDFromCtx(req.Context()) {
			notFound(w, req)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// routePath is the request's path relative to the router serving it.
func routePath(req *http.Request) string {
	if rctx := chi.RouteContext(req.Context()); rctx != nil && rctx.RoutePath != "" {
		return rctx.RoutePath
	}
	return "/"
}
