package api

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/lyeve-labs/lyeve-core/internal/debug"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// The readers of the policy a route declares for itself. The engine keeps
// policy only for the routes it serves: a rate limit row, a credential root
// and a session-only pattern. A route of any other owner that declares
// nothing gets none of them, and the document describes it from its method,
// pattern and group.

// DeclaredPublicRateLimits reads the limits public routes declare, keyed the
// way the limiter's Wrap keys a route. The limiter wraps no other group, so a
// limit on another group's route is left out. So is one whose rate or burst
// is not positive, which would refuse the route's traffic instead of pacing
// it. WarnUnmountableRoutes reports both at boot. The routers merge these
// over the engine's own rows, and the runtime reads them to report the
// limits in force.
func DeclaredPublicRateLimits(sets []plugin.PluginRoutes) map[string]apimw.PublicRateLimitConfig {
	var out map[string]apimw.PublicRateLimitConfig
	for _, pr := range sets {
		for _, rd := range pr.Routes {
			if !appliedRateLimit(rd) {
				continue
			}
			if out == nil {
				out = map[string]apimw.PublicRateLimitConfig{}
			}
			out[rd.Method+":"+rd.Pattern] = apimw.PublicRateLimitConfig{Rate: rd.RateLimit.Rate, Burst: rd.RateLimit.Burst}
		}
	}
	return out
}

// appliedRateLimit reports whether the public limiter enforces the limit a
// route declares.
func appliedRateLimit(rd plugin.RouteDecl) bool {
	rl := rd.RateLimit
	return rl != nil && rd.Group == plugin.GroupPublic && rl.Rate > 0 && rl.Burst > 0
}

// sensitiveRoutes answers whether the route a request is addressed to
// declared its bodies sensitive. The pattern comes from the routing tree
// rather than from the request, so a request a middleware refuses before
// routing is judged by the route it named. Nil when no route declares it, so
// the idempotency slot pays for no lookup.
func sensitiveRoutes(mux routeFinder, sets []plugin.PluginRoutes) func(*http.Request) bool {
	keys := sensitiveKeys(sets)
	if len(keys) == 0 {
		return nil
	}
	return routeIn(mux, keys)
}

// sensitiveKeys is every route that declared its bodies sensitive, as grantKey
// writes it.
func sensitiveKeys(sets []plugin.PluginRoutes) map[string]bool {
	keys := map[string]bool{}
	for _, pr := range sets {
		for _, rd := range pr.Routes {
			if rd.Sensitive {
				keys[grantKey(rd.Method, rd.Pattern)] = true
			}
		}
	}
	return keys
}

// captureWithholds answers whether request capture keeps the bodies of a
// request out of its entry: the route declared them sensitive, or no route
// matches. A path one slash or one letter off a route that takes a secret
// carries the same secret, and nothing here says which route was meant. A path
// a plugin serves without a route of the engine's is no mistake and is
// captured in full.
func captureWithholds(mux routeFinder, sets []plugin.PluginRoutes) func(*http.Request) bool {
	sensitive := sensitiveKeys(sets)
	return func(r *http.Request) bool {
		pattern := routePatternOf(mux, r)
		return unserved(r, pattern) || inRoutes(sensitive, r.Method, pattern)
	}
}

// orDebugReport answers what sensitive does, and true as well for a request a
// debug report may answer. Only a super admin may read a report, and what the
// request capture and the idempotency slot keep is read by every admin of the
// tenant. sensitive may be nil, and with the tracer off it is returned as it is.
func orDebugReport(tracer bool, sensitive func(*http.Request) bool) func(*http.Request) bool {
	if !tracer {
		return sensitive
	}
	reports := debug.Reports(tracer, debug.SuperAdminFromClaims())
	return func(r *http.Request) bool {
		return reports(r) || (sensitive != nil && sensitive(r))
	}
}

// unserved reports whether a request with this pattern reached no route and no
// path a plugin claimed.
func unserved(r *http.Request, pattern string) bool {
	_, claimed := r.Context().Value(pathTenantKey{}).(string)
	return pattern == "" && !claimed
}

// engineSuperAdminRoutes are the routes the engine serves to a super admin
// alone, as grantKey writes them. The pprof routes answer every method, so
// crossTenantCall knows them by their prefix. A router test holds the list to
// the role gates.
var engineSuperAdminRoutes = []string{
	"GET /api/admin/users",
	"POST /api/admin/users",
	"PUT /api/admin/users/{id}/roles",
	"PUT /api/admin/users/{id}/state",
	"PUT /api/admin/users/{id}/password",
	"DELETE /api/admin/users/{id}",
	"POST /api/admin/schemas/import",
	"GET /api/admin/openapi/admin.json",
	"GET /api/admin/config",
	"PUT /api/admin/config",
	"GET /api/admin/security/controls",
	"PUT /api/admin/plugins/{name}/config",
	"POST /api/admin/plugins/{name}/config/reset",
	"POST /api/admin/gdpr/export",
	"POST /api/admin/gdpr/erase",
	"POST /api/admin/gdpr/subject-digests",
	"GET /api/admin/debug/latency",
	"POST /api/admin/debug/gc-config",
	"GET /api/admin/debug/goroutines",
	"GET /api/admin/metrics",
}

// poolHealthRoute answers an admin too, but gives a super admin alone the
// connections, errors and slow queries of every tenant.
const poolHealthRoute = "GET /api/admin/pool/health"

const pprofPrefix = "/api/admin/debug/pprof/"

// tenantNames are the query and path parameters that name a tenant on a route
// a tenant's own admin may call too.
var tenantNames = map[string]bool{"tenant": true, "tenant_id": true, "tenantID": true}

// tenantParents are the path segments whose next one is a tenant, whatever the
// route calls that parameter.
var tenantParents = map[string]bool{"tenant": true, "tenants": true}

// crossTenantCall answers whether a super admin's request was about a tenant
// other than the one it ran in: its route admits a super admin alone, or its
// URL names another tenant. A URL no route matches may name one anywhere, so
// it counts as well. Any other call of theirs is work in that tenant, whose
// capture rules and replays depend on it.
//
// An install with MULTI_TENANT unset can still hold several tenants. A request
// that ran in one beside the default proves it, and slugs is asked for a request
// that ran in the default and is about another one. Nil when nothing keeps
// tenants.
func crossTenantCall(multiTenant bool, slugs core.TenantSlugsFunc, mux routeFinder, sets []plugin.PluginRoutes) func(r *http.Request, tenant string) bool {
	if !multiTenant && slugs == nil {
		return nil
	}
	crossTenant := map[string]bool{poolHealthRoute: true}
	for _, key := range engineSuperAdminRoutes {
		crossTenant[key] = true
	}
	for _, rd := range declaredRoutes(sets) {
		if rd.Group == plugin.GroupSuperAdmin {
			crossTenant[grantKey(rd.Method, rd.Pattern)] = true
		}
	}
	about := func(r *http.Request, tenant string) bool {
		if !apimw.CalledBySuperAdmin(r.Context()) {
			return false
		}
		rctx := chi.NewRouteContext()
		pattern := findRoute(mux, rctx, r)
		if unserved(r, pattern) || strings.HasPrefix(pattern, pprofPrefix) || inRoutes(crossTenant, r.Method, pattern) {
			return true
		}
		parent := ""
		for seg := range strings.SplitSeq(pattern, "/") {
			if name, ok := strings.CutPrefix(seg, "{"); ok {
				name, _, _ = strings.Cut(strings.TrimSuffix(name, "}"), ":")
				if (tenantNames[name] || tenantParents[parent]) && rctx.URLParam(name) != tenant {
					return true
				}
			}
			parent = seg
		}
		for name, values := range r.URL.Query() {
			for _, v := range values {
				if tenantNames[name] && v != "" && v != tenant {
					return true
				}
			}
		}
		return false
	}
	if multiTenant {
		return about
	}
	return func(r *http.Request, tenant string) bool {
		return about(r, tenant) && (tenant != core.DefaultTenantSlug || severalTenants(r.Context(), slugs))
	}
}

// severalTenants reports whether the install holds a tenant beside the default
// one. The default tenant always exists and has no row with MULTI_TENANT unset,
// so a count of the rows would miss it. A disabled tenant is one of them,
// because its accounts are still listed.
//
// A list that cannot be read answers yes, because a capture filed under no
// tenant is read by a super admin alone. The client may have gone by now, so
// its canceled request does not decide that, and the warning names no tenant.
func severalTenants(ctx context.Context, slugs core.TenantSlugsFunc) bool {
	ctx, cancel := context.WithTimeout(core.WithTenantID(engine.Detach(ctx), ""), 2*time.Second)
	defer cancel()
	all, err := slugs(ctx)
	if err != nil {
		slog.WarnContext(ctx, "could not list the tenants, filing the capture under none", "error", err)
		return true
	}
	return slices.ContainsFunc(all, func(slug string) bool { return slug != core.DefaultTenantSlug })
}

// markSensitive wraps the idempotency slot's middleware so it meets a request
// for a credential route already marked for core.IsSensitiveRoute. The requests
// are the ones request capture withholds the bodies of: those sensitive answers
// for, and those for the engine's own credential routes.
func markSensitive(slot func(http.Handler) http.Handler, sensitive func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		h := slot(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if apimw.EngineCredentialPath(r.URL.Path) || (sensitive != nil && sensitive(r)) {
				r = r.WithContext(core.WithSensitiveRoute(r.Context()))
			}
			h.ServeHTTP(w, r)
		})
	}
}

// routeIn answers whether the route mux serves a request under is one of
// keys, which hold "METHOD pattern" as grantKey writes it.
func routeIn(mux routeFinder, keys map[string]bool) func(*http.Request) bool {
	return func(r *http.Request) bool {
		pattern := routePatternOf(mux, r)
		return pattern != "" && inRoutes(keys, r.Method, pattern)
	}
}

// inRoutes reports whether keys holds the route a request for method is
// served under. A HEAD request is served by the GET route.
func inRoutes(keys map[string]bool, method, pattern string) bool {
	return keys[grantKey(method, pattern)] ||
		method == http.MethodHead && keys[grantKey(http.MethodGet, pattern)]
}

// declaredRoutes flattens every set into one list, for a reader that asks
// whether any declaration marks a route.
func declaredRoutes(sets []plugin.PluginRoutes) []plugin.RouteDecl {
	var out []plugin.RouteDecl
	for _, pr := range sets {
		out = append(out, pr.Routes...)
	}
	return out
}

// tenantFeaturesPattern is where the licensing implementation serves the
// features withheld from one tenant.
const tenantFeaturesPattern = "/api/admin/tenant-features/{tenant}"

// licenseRouteServed reports whether the licensing implementation mounted a
// route for method and pattern.
func (o *routerOptions) licenseRouteServed(method, pattern string) bool {
	for _, set := range o.ownerRoutes {
		if !o.licenseOwners[set.Name] {
			continue
		}
		for _, rd := range set.Routes {
			if strings.EqualFold(rd.Method, method) && rd.Pattern == pattern {
				return true
			}
		}
	}
	return false
}

// documentedOwnerRoutes is every owner's routes but the licensing
// implementation's, which the document describes in the engine's own words.
func (o *routerOptions) documentedOwnerRoutes() []plugin.PluginRoutes {
	if len(o.licenseOwners) == 0 {
		return o.ownerRoutes
	}
	out := make([]plugin.PluginRoutes, 0, len(o.ownerRoutes))
	for _, set := range o.ownerRoutes {
		if !o.licenseOwners[set.Name] {
			out = append(out, set)
		}
	}
	return out
}

// declaredRouteSets is every set of route declarations the router mounts,
// the plugins' first and then the other owners', for a reader that treats a
// declaration the same whoever made it.
func (o *routerOptions) declaredRouteSets() []plugin.PluginRoutes {
	if len(o.ownerRoutes) == 0 {
		return o.pluginRoutes
	}
	out := make([]plugin.PluginRoutes, 0, len(o.pluginRoutes)+len(o.ownerRoutes))
	out = append(out, o.pluginRoutes...)
	return append(out, o.ownerRoutes...)
}
