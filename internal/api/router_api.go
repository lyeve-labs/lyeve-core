package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/debug"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/metrics"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// NewAPIRouter builds the public content API HTTP router with JWT auth, CORS,
// tenant isolation, and plugin routes. External apps authenticate via Bearer token.
// Pass nil for hookRegistry to use a fresh empty registry.
func NewAPIRouter(pool db.DB, cfg *config.Config, hookRegistry *hooks.Registry, opts ...RouterOption) (http.Handler, error) {
	if hookRegistry == nil {
		hookRegistry = hooks.NewRegistry()
	}
	o := applyRouterOptions(opts)

	r := chi.NewRouter()
	root := r
	// Access logging first, so every response the router produces is recorded,
	// including the ones the guards below refuse without reaching a handler.
	applyAccessLogging(r, "cms-api")
	// Built-in middleware (rate limiter, response time, etc.). The caller's
	// address is resolved ahead of it, so the per-address limiter and the IP
	// allowlist see the client rather than the proxy in front of the engine.
	applyBuiltinMiddleware(r, cfg, pluginBodyOverrides(o.declaredRouteSets(), cfg.MaxBodyBytes),
		apimw.APISecurityHeaders(cfg.SecureCookie),
		apimw.StripUntrustedProxyHeaders(o.trustedProxies),
		apimw.ClientAddress(o.trustedProxies, cfg.ConsoleKeys()...))
	// The tenant-scoped part of the /api/v1 chain, filled below and passed by
	// a custom path in the tenant its provider names.
	chain := &tenantChain{}
	applyCustomRoutes(r, o.customRoutes, chain)
	r.Use(middleware.Recoverer)
	r.Use(reportPanics)
	r.Use(apimw.AllowedHosts(cfg.AllowedHosts))
	r.Use(apimw.HTTPSRedirect(cfg.SecureCookie))
	// Content-Type enforcement: rejects mutation requests (POST/PUT/PATCH)
	// that carry a non-JSON content type. Multipart/form-data is allowed
	// for file-upload endpoints. GET/DELETE/OPTIONS/HEAD pass through.
	// Placed AFTER APISecurityHeaders so 415 responses carry security headers.
	r.Use(apimw.RequireJSONContentType(declaredMediaTypes(r, o.declaredRouteSets())))
	r.Use(apimw.Locale)
	// A preflight to a public delivery path is answered for any origin before
	// the CORS answer below, which names only the CORS_ORIGINS sites.
	r.Use(deliveryPreflight)
	r.Use(corsMiddleware(CORSConfig{
		Origins:          cfg.CORSOrigins,
		AllowCredentials: false,
		PreflightMaxAge:  cfg.CORSPreflightMaxAge,
		AllowMethods:     cfg.CORSAllowMethods,
		AllowHeaders:     allowedHeaders(cfg.CORSAllowHeaders, o.declaredRouteSets()),
		ExposeHeaders:    exposedHeaders(cfg.CORSExposeHeaders, o.declaredRouteSets()),
		AllowedDomains:   cfg.CORSAllowedDomains,
	}))
	// Pre-auth middleware: a plugin implementing
	// core.PreAuthMiddlewareProvider injects tenant context here, before JWT
	// auth and TenantHeader consume it. See WithPreAuthMiddleware.
	for _, mw := range o.preAuth {
		r.Use(mw)
	}
	// An admin token is for the admin API. Here it is refused outright,
	// on every route, rather than read as no credential.
	r.Use(refuseAdminTokens)
	// A site member's token, admitted on the routes that declare they take
	// one and refused on every other. It is read ahead of every credential
	// reader and of the chain below, so nothing after this point meets a
	// member anywhere else.
	memberRoutes, err := memberRouteKeys(o.declaredRouteSets())
	if err != nil {
		return nil, fmt.Errorf("api router: %w", err)
	}
	r.Use(memberAuth(cfg.JWTSecrets, routeIn(root, memberRoutes), o.memberTypes, o.memberships))
	r.Use(carryOrganizations(o.organizations))

	// Kubernetes health probes
	if o.healthProbes != nil {
		r.Get("/healthz", healthzHandler(o.healthProbes))
		r.Get("/readyz", readyzHandler(o.healthProbes))
		r.Get("/startup", startupHandler(o.healthProbes))
	}

	// JWKS
	// Public and unauthenticated: an external service verifying a CMS-issued
	// token has no token of its own to present. Mounted on the outer router,
	// before JWT auth, for the same reason the probes are. auth.JWKSHandler
	// answers with an empty keyset when no Ed25519 key is active, which is a
	// valid JWKS rather than an error.
	r.Get("/.well-known/jwks.json", auth.JWKSHandler())

	// The registry the content path reads. It is whatever engine a plugin
	// registered, and no engine at all when none has, which every content
	// route answers as 503 naming the reason rather than an empty page.
	contentSchemas := o.schemaSource
	if contentSchemas == nil {
		contentSchemas = core.AbsentSchemaSource{}
	}
	if schemaEngineAbsent(contentSchemas) {
		warnNoSchemaEngine()
	}
	schemaPresent := func() bool { return !schemaEngineAbsent(contentSchemas) }

	contentStore := newContentStore(pool, contentSchemas, cfg.CacheTTL, cfg.CacheMaxEntries, cfg.CacheListMaxBytes).
		WithValueShaper(o.contentValueShaper)
	// Hand the same instance to the plugin host: a plugin that writes content
	// must invalidate the very caches these reads are served from.
	if o.contentStoreSink != nil {
		o.contentStoreSink(contentStore)
	}
	// A schema edit never touches a content write path, so nothing here drops
	// the rows cached against the old column set. The plugin that edits a
	// schema drops the content caches through the shared content store.
	userStore := db.NewUserStore(pool)
	sessionVersion := tokenVersionGetter(newSessionVersions(userStore, pool))
	// Auto-mounted via RoutesPlugin.

	contentHandler := &ContentHandler{store: contentStore, schemas: contentSchemas, rules: o.contentRules, hooks: hookRegistry, perms: o.permissionChecker, localizer: o.contentLocalizer, revisions: o.recordRevisions, streamDeadlineWarn: new(sync.Once), streamSlots: new(streamSlots),
		streamCredential: streamCredential(sessionVersion, o.apiKeyAuth)}

	secureCook := cfg.SecureCookie
	authHandler := NewAuthHandler(userStore, o.mfaStore, pool, cfg.JWTSecret, cfg.JWTExpirySecs, secureCook, cfg.PasswordHashAlgo)
	authHandler.WithSharedLockoutBackend(o.lockoutBackend)
	authHandler.WithMemberships(o.memberships)
	authHandler.host = o.scalingHost
	// Wire per-tenant DEK encryption. Prefer a KeyStore injected by the runtime
	// (KEK resolved through the secret-custody chain). Otherwise fall back to
	// building one from ENCRYPTION_KEY.
	if ks := resolveKeyStore(o, cfg); ks != nil {
		authHandler.WithKeyStore(ks)
	}

	r.Route("/api/v1", func(r chi.Router) {
		// A path a flow claimed under /api/v1 is answered before this
		// prefix's credential readers, when no route here matches it: it is
		// public, and passes the tenant chain below in the tenant its path
		// names, like one outside the prefix.
		r.Use(customRoutesFirst(r, o.customRoutes, chain))
		// A route that carries its tenant names it here, so the chain below
		// runs in that tenant rather than the host's.
		r.Use(routeTenantsFirst(r, "/api/v1", tenantOfRoutes(o.pluginRoutes)))
		// Auth middlewares scoped to /api/v1.
		r.Use(jwtAuth(cfg.JWTSecrets, cfg.SecureCookie))
		// Trusted external issuers (cross-service JWT trust).
		r.Use(trustedIssuerAuth(cfg.TrustedIssuerPolicies, userStore, o.adminSeats(userStore)))
		// API key auth: runs after JWT. Injects claims when X-API-Key header
		// present. Passed via WithAPIKeyAuth from the runtime.
		if o.apiKeyAuth != nil {
			r.Use(o.apiKeyAuth)
		}
		// Every request a key makes is recorded here, straight after the key
		// is read, so a refusal and a plugin route are logged as well as the
		// engine's own routes.
		if o.apiKeyAudit != nil {
			r.Use(o.apiKeyAudit)
		}
		// From here on is the tenant chain, which a custom path passes too.
		// Tenant isolation. TenantHeader resolves the slug into ctx, and TenancyConn
		// then acquires a per-request *sql.Conn, applies engine-appropriate
		// isolation (Postgres: SET search_path, MySQL/MSSQL: USE database), and
		// stashes it on ctx so every DB query inside the request stays in the
		// tenant scope (a sql.Conn-based middleware, not a pool-acquire hook).
		if o.tenantValidator != nil {
			chain.mws = append(chain.mws, apimw.TenantHeader(cfg.MultiTenant, o.tenantValidator))
		} else {
			chain.mws = append(chain.mws, apimw.TenantHeader(cfg.MultiTenant))
		}
		// The tenant is proven here, so a tenant with a limit of its own is
		// charged to it from this point.
		chain.mws = append(chain.mws, tenantRateLimit(cfg, o))
		if cfg.MultiTenant {
			chain.mws = append(chain.mws, apimw.TenancyConn(pool, newTenancyForEngine(pool, apimw.TenantIDFromContext)))
		}
		// ReadOnlyArchived: reject mutating requests against archived tenants
		// with HTTP 423 Locked. Only active when a tenant archived check is
		// supplied through WithArchivedChecker.
		if o.archivedChecker != nil {
			chain.mws = append(chain.mws, apimw.ReadOnlyArchived(o.archivedChecker))
		}
		// Request capture: records full request/response for debugging.
		// Positioned after tenant/auth middleware so the captured entry
		// includes the resolved TenantID. The bodies of a route that declared
		// them sensitive stay out of it, and so do those of a request that
		// matches no route or gets a debug report. The lookup asks the outer
		// router, which knows every pattern under this prefix.
		// Debug mode, after it: X-Debug header gated behind super admin.
		// Replaces response body with timing breakdown report.
		chain.mws = append(chain.mws,
			apimw.RequestCaptureWithPolicy(o.requestCapture, orDebugReport(cfg.DebugTracer, captureWithholds(root, o.declaredRouteSets())), o.capturePolicy, crossTenantCall(cfg.MultiTenant, root, o.declaredRouteSets())),
			debug.Handler(cfg.DebugTracer, debug.SuperAdminFromClaims()))
		chain.mws = append(chain.mws, o.admission...)
		// A session the engine has ended reaches the plugin middleware with
		// no caller, and gets its claims back before the routes judge it.
		hideEnded, restoreEnded := hideEndedSession(sessionVersion)
		chain.mws = append(chain.mws, hideEnded)
		// Caller-supplied extra middleware.
		chain.mws = append(chain.mws, o.extra...)
		// The idempotency slot, filled through
		// core.IdempotencyMiddlewareProvider and mounted after every extra
		// middleware and before the routes, the position that interface
		// documents. It sits inside the debug report, so it stores the route's
		// own answer and never the report.
		if o.idempotency != nil {
			chain.mws = append(chain.mws, markSensitive(o.idempotency, sensitiveRoutes(root, o.declaredRouteSets())))
		}
		chain.mws = append(chain.mws, restoreEnded)
		r.Use(chain.mws...)

		// Mount the routes the plugins and the other owners declared.
		publicRL := buildPublicRateLimiter(o)
		mountDeclaredRoutes(r, o.pluginRoutes, o.ownerRoutes, o.entitlements.Withholds, "/api/v1", true, cfg.MaxJSONBodyBytes, publicRL, apimw.RequirePublicTenant(cfg.MultiTenant, o.tenantRoster), tokenVersionCheck(sessionVersion))

		// Public: obtain Bearer token (rate-limited to prevent brute-force).
		// Body-capped for the same reason as its admin counterpart: this is
		// reachable without a credential, so it needs the ceiling more than the
		// authenticated routes do.
		tokenGuard := apimw.ContentLengthLimit(cfg.MaxJSONBodyBytes)
		if publicRL != nil {
			r.With(tokenGuard, publicRL.WrapFunc("POST", "/api/v1/auth/token")).Post("/auth/token", authHandler.Token)
		} else {
			r.With(tokenGuard).Post("/auth/token", authHandler.Token)
		}

		// Public delivery: the published entries of the types a tenant
		// marked, for anyone and in a form a shared cache may keep. Outside
		// the authenticated group, limited and guarded like a public plugin
		// route, and the tenant comes from the host alone.
		delivery := deliveryCachePolicy(cfg.DeliveryMaxAge, cfg.DeliverySharedMaxAge)
		for pattern, serve := range map[string]http.HandlerFunc{
			"/delivery/{schema}":      contentHandler.DeliveryList,
			"/delivery/{schema}/{id}": contentHandler.DeliveryGet,
		} {
			chain := []func(http.Handler) http.Handler{deliveryCORS, apimw.ContentLengthLimit(cfg.MaxJSONBodyBytes)}
			if publicRL != nil {
				chain = append(chain, publicRL.WrapFunc(http.MethodGet, "/api/v1"+pattern))
			}
			chain = append(chain, apimw.RequirePublicTenant(cfg.MultiTenant, o.tenantRoster), refuseCredentials, apimw.CacheWithPolicy(delivery))
			r.With(chain...).Get(pattern, serve)
		}

		// Auto-mounted via RoutesPlugin.

		// Operational health probes: any authenticated role.
		//
		// Mounted outside the scoped group below. RequireScoped derives the
		// required scope from the path, so a probe under it demands
		// "health:read", and an API key can only be issued with scopes the
		// operator knows to ask for. There is no scope catalog to learn that
		// name from, so a key minted for content work would answer 403 on a
		// probe that returns nothing but liveness. Authentication still applies.
		r.Group(func(r chi.Router) {
			r.Use(requireAuth)
			r.Use(tokenVersionCheck(sessionVersion))
			r.Get("/health", healthHandlerFn(pool))
			r.Get("/ready", readyHandlerFn(pool, schemaCount(contentSchemas), schemaPresent))
		})

		// All routes below require auth (JWT or API key).
		r.Group(func(r chi.Router) {
			r.Use(requireAuth)
			r.Use(tokenVersionCheck(sessionVersion))
			r.Use(apimw.CSRFCheck)
			r.Use(apimw.ContentLengthLimit(cfg.MaxJSONBodyBytes))
			// API key scope enforcement: gates API key requests based on their
			// scopes. JWT requests are unaffected.
			r.Use(apimw.RequireScoped)

			// Schema: read-only for all API consumers. The authoring routes
			// belong to whichever plugin registered the engine. These stay,
			// because a client reading content has to discover what it may
			// read without holding admin rights, and they answer 503 rather
			// than an empty list when no engine is registered.
			catalog := &schemaCatalog{source: o.schemaSource, perms: o.permissionChecker}
			r.With(apimw.CacheWithPolicy(apimw.DefaultSchemaPolicy)).Get("/schemas", catalog.List)
			r.With(apimw.CacheWithPolicy(apimw.DefaultSchemaPolicy)).Get("/schemas/{name}", catalog.Get)

			// Content reads: any authenticated role. A strong ETag answers a
			// repeated read with 304. A read made with a credential, as every
			// read here is, is answered private, so no shared cache stores it.
			// Content a shared cache may keep is served on /delivery above.
			r.With(apimw.CacheWithPolicy(apimw.DefaultContentPolicy)).Get("/content/{schema}", contentHandler.List)
			r.With(apimw.CacheWithPolicy(apimw.DefaultContentPolicy)).Get("/content/{schema}/cursor", contentHandler.ListCursor)
			r.With(apimw.CacheWithPolicy(apimw.DefaultContentPolicy)).Get("/content/{schema}/aggregate", contentHandler.Aggregate)
			// Stream: no cache policy (SSE, chunked transfer).
			r.Get("/content/{schema}/stream", contentHandler.Stream)
			r.With(apimw.CacheWithPolicy(apimw.DefaultContentPolicy)).Get("/content/{schema}/{id}", contentHandler.Get)
			r.With(apimw.CacheWithPolicy(apimw.DefaultContentPolicy)).Get("/content/{schema}/{id}/relations/{field}", contentHandler.ListRelations)
			r.With(apimw.CacheWithPolicy(apimw.DefaultContentPolicy)).Get("/content/{schema}/{id}/revisions", contentHandler.ListRevisions)

			// Content writes: editor, admin, super_admin only. A site member
			// passes the role gate of the three that take a member token,
			// and the type's rule, the row rule and the owner decide.
			r.With(membersOr(requireRole("editor", "admin", "super_admin"))).Post("/content/{schema}", contentHandler.Create)
			r.With(requireRole("editor", "admin", "super_admin")).Post("/content/{schema}/bulk", contentHandler.BulkCreate)
			r.With(membersOr(requireRole("editor", "admin", "super_admin"))).Put("/content/{schema}/{id}", contentHandler.Update)
			r.With(membersOr(requireRole("editor", "admin", "super_admin"))).Delete("/content/{schema}/{id}", contentHandler.Delete)
			r.With(requireRole("editor", "admin", "super_admin")).Put("/content/{schema}/{id}/relations/{field}", contentHandler.SetRelations)
			r.With(requireRole("editor", "admin", "super_admin")).Put("/content/{schema}/{id}/publish", contentHandler.Publish)
			r.With(requireRole("editor", "admin", "super_admin")).Put("/content/{schema}/{id}/unpublish", contentHandler.Unpublish)
			r.With(requireRole("editor", "admin", "super_admin")).Put("/content/{schema}/{id}/revisions/{rev_id}/restore", contentHandler.RestoreRevision)
		})

		// A public route with no limit of its own runs on the general limit,
		// the global cap, unless no global cap is set: then it runs unlimited,
		// a silent brute-force gap, and Verify names it. The routes on the
		// general limit are listed once, so an operator can see which an
		// administrator may give a limit of their own.
		if publicRL != nil {
			if err := publicRL.Verify(); err != nil {
				slog.Error("public rate-limit config gap: add missing entries or set a global cap", "err", err)
			} else if general := publicRL.GeneralRoutes(); len(general) > 0 {
				slog.Info("public routes on the general rate limit", "routes", general)
			}
		}
	})

	return r, nil
}

// newContentStore builds the content store the API serves, with its item and
// list read caches. The content handler tests build theirs here too, so they
// read through the same caches an install does. A test over an uncached store
// passes whatever the store does with a cached row.
//
// The kernel's content caches stay in process memory whatever CACHE_DRIVER
// says. A write drops its tenant's lists by key prefix, which a shared backend
// would have to scan for. Replicas keep their memory caches coherent through
// the instance bus only once a plugin providing core.ClusterTransportProvider
// attaches a transport to it. Without one the process runs as a single
// instance, and a write on another replica reaches these caches only when
// their entries expire. The list cache is bounded in bytes, because pages
// differ in size by their limit and their rows.
func newContentStore(pool db.DB, schemas core.SchemaSource, ttl time.Duration, maxEntries int, listMaxBytes int64) *db.ContentStore {
	cacheCfg := cache.CacheConfig{
		Driver:     "memory",
		TTL:        ttl,
		MaxEntries: maxEntries,
	}
	itemCache, ierr := cache.New[*domain.Content](cacheCfg, "content:item")
	if ierr != nil {
		slog.Error("failed to init item cache; falling back to no-cache", "error", ierr)
		itemCache = nil
	}
	listCache := cache.NewMemoryBytes[string, []*domain.Content](listMaxBytes, ttl, db.PageBytes)
	return db.NewContentStoreWithCache(pool, schemas, itemCache, listCache).OnListCacheRead(metrics.RecordContentListCache)
}
