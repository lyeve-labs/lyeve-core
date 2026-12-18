package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// The global limit in these tests refills so slowly that no token comes back
// while a test runs, on any dialect, so every count below is exact.
const (
	tenantLimitTestRate  = 0.001
	tenantLimitTestBurst = 3

	limitedTenant   = "tenant_a" // has a limit of its own in most tests
	otherTenant     = "tenant_b" // has none, or one of its own where a test says so
	disabledTenant  = "tenant_c" // has a stored limit that is switched off
	tenantLimitHost = "b.tenants.test"
	tenantLimitAddr = "192.0.2.1"
	tenantLimitJWT  = "test-secret-for-tenant-rate-limits-0123456789"
)

// fakeTenantLimits is the resolver a plugin registers, kept in memory.
type fakeTenantLimits struct {
	mu       sync.Mutex
	limits   map[string]core.RouteRateLimit
	disabled map[string]bool
	refusals []string
}

func newFakeTenantLimits(limits map[string]core.RouteRateLimit) *fakeTenantLimits {
	return &fakeTenantLimits{limits: limits, disabled: map[string]bool{disabledTenant: true}}
}

func (f *fakeTenantLimits) TenantRateLimit(tenantID, address string) (core.RouteRateLimit, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.limits[tenantID]
	if !ok || f.disabled[tenantID] {
		return core.RouteRateLimit{}, false
	}
	return l, true
}

func (f *fakeTenantLimits) TenantRateLimitRefused(r core.TenantRateLimitRefusal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusals = append(f.refusals, r.TenantID+" "+r.Address+" "+r.Method+" "+r.Path)
}

func (f *fakeTenantLimits) refused() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.refusals...)
}

// flowPaths answers the paths a flow claimed, outside and inside /api/v1,
// each in the tenant that claimed it.
type flowPaths map[string]string

func (p flowPaths) CustomRoute(r *http.Request) (http.Handler, string) {
	tenant, ok := p[r.URL.Path]
	if !ok {
		return nil, ""
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }), tenant
}

// tenantLimitRig is one database with an account in each tenant, an API key
// for the limited tenant, and the requests every test sends.
type tenantLimitRig struct {
	pool     db.DB
	sessions map[string]string // tenant to a signed session
	keys     map[string]string // API key to tenant
}

func newTenantLimitRig(t *testing.T, pool db.DB) *tenantLimitRig {
	t.Helper()
	rig := &tenantLimitRig{pool: pool, sessions: map[string]string{}, keys: map[string]string{"key-tenant-a": limitedTenant}}
	users := db.NewUserStore(pool)
	for _, tenant := range []string{limitedTenant, otherTenant, disabledTenant} {
		u, err := users.Create(context.Background(), fmt.Sprintf("rl-%s-%s@example.com", tenant, uuid.NewString()[:8]), "x", []string{"admin"}, tenant)
		require.NoError(t, err)
		tok, err := auth.Sign(tenantLimitJWT, 3600, u.ID, u.Email, []string{"admin"}, tenant, u.TokenVersion, time.Now())
		require.NoError(t, err)
		rig.sessions[tenant] = tok
	}
	return rig
}

// routers builds both routers with fresh limiter state.
func (rig *tenantLimitRig) routers(t *testing.T, limits *fakeTenantLimits) (admin, content http.Handler) {
	t.Helper()
	cfg := testConfig()
	cfg.JWTSecret = tenantLimitJWT
	cfg.JWTSecrets = []string{tenantLimitJWT}
	cfg.MultiTenant = true
	cfg.RateLimitRPS = tenantLimitTestRate
	cfg.RateLimitBurst = tenantLimitTestBurst
	cfg.CORSOrigins = []string{"https://app.example.com"}

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	routes := []plugin.PluginRoutes{{Name: "rl-probe", Routes: []plugin.RouteDecl{
		{Method: http.MethodGet, Pattern: "/api/admin/rl-probe/items", Group: plugin.GroupAdmin, Handler: ok},
		{Method: http.MethodGet, Pattern: "/api/v1/rl-probe/items", Group: plugin.GroupAuth, Handler: ok},
		{Method: http.MethodGet, Pattern: "/api/v1/rl-probe/public", Group: plugin.GroupPublic, Handler: ok},
	}}}
	// Domain routing as a plugin does it: only a rostered host names a tenant.
	hostRouting := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == tenantLimitHost {
				r = r.WithContext(core.WithTenantID(r.Context(), otherTenant))
			}
			next.ServeHTTP(w, r)
		})
	}
	keyAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tenant, ok := rig.keys[r.Header.Get("X-API-Key")]; ok {
				claims := &core.AuthClaims{UserID: uuid.NewString(), TenantID: tenant, Roles: []string{"editor"}, Scopes: []string{"*:*"}, IsAPIKey: true}
				r = r.WithContext(context.WithValue(r.Context(), core.ClaimsKey, claims))
			}
			next.ServeHTTP(w, r)
		})
	}
	roster := map[string]bool{limitedTenant: true, otherTenant: true, disabledTenant: true}
	opts := []RouterOption{
		WithLifetime(testLifetime(t)),
		WithHealthProbes(NewProbeRegistry()),
		WithPluginRoutes(routes),
		WithCustomRoutes(flowPaths{"/hooks/flow": limitedTenant, "/api/v1/flow-hook": limitedTenant}),
		WithPreAuthMiddleware(hostRouting),
		WithAPIKeyAuth(keyAuth),
		WithTenantValidator(func(_ context.Context, slug string) bool { return roster[slug] }),
		WithTenantRoster(func(context.Context) (int, error) { return len(roster), nil }),
		WithAdminTokenStore(newFakeAdminTokens(rig.pool)),
	}
	if limits != nil {
		opts = append(opts, WithTenantRateLimits(limits))
	}

	admin, err := NewAdminRouter(rig.pool, cfg, opts...)
	require.NoError(t, err)
	content, err = NewAPIRouter(rig.pool, cfg, nil, opts...)
	require.NoError(t, err)
	return admin, content
}

// send serves one request from the test address, shaped by each edit.
func send(h http.Handler, method, path string, edits ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = tenantLimitAddr + ":40000"
	for _, edit := range edits {
		edit(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func bearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func header(name, value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(name, value) }
}

func preflight(r *http.Request) {
	r.Header.Set("Origin", "https://app.example.com")
	r.Header.Set("Access-Control-Request-Method", http.MethodGet)
}

// rlCall is one kind of request a test repeats.
type rlCall struct {
	name         string
	method, path string
	edits        []func(*http.Request)
}

func (c rlCall) on(h http.Handler) *httptest.ResponseRecorder {
	return send(h, c.method, c.path, c.edits...)
}

// takes asserts that n requests pass the limiters and the next is refused
// with limit as its RateLimit-Limit. It returns the refusal.
func takes(t *testing.T, h http.Handler, c rlCall, n, limit int) *httptest.ResponseRecorder {
	t.Helper()
	for i := 1; i <= n; i++ {
		rec := c.on(h)
		require.NotEqual(t, http.StatusTooManyRequests, rec.Code, "%s: request %d of %d was refused (RateLimit-Limit %s)",
			c.name, i, n, rec.Header().Get("RateLimit-Limit"))
	}
	rec := c.on(h)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "%s: request %d must be refused", c.name, n+1)
	assert.Equal(t, fmt.Sprint(limit), rec.Header().Get("RateLimit-Limit"), "%s: the refusal names the limit charged", c.name)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"), c.name)
	return rec
}

// forEachTenantLimitDialect runs fn on a database of each selected dialect.
func forEachTenantLimitDialect(t *testing.T, fn func(t *testing.T, rig *tenantLimitRig)) {
	t.Helper()
	forEachProbeDialect(t, func(t *testing.T, pool db.DB) { fn(t, newTenantLimitRig(t, pool)) })
}

// The requests of each router that carry the limited tenant's credential,
// and one each router answers with no tenant.
func (rig *tenantLimitRig) limitedCalls() (admin, content rlCall) {
	return rlCall{"admin session", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){bearer(rig.sessions[limitedTenant])}},
		rlCall{"content session", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){bearer(rig.sessions[limitedTenant])}}
}

func untenanted(path string) rlCall {
	return rlCall{"untenanted " + path, http.MethodGet, path, nil}
}

func TestTenantRateLimit_TenantTrafficLeavesTheAddressAllowance(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		limits := newFakeTenantLimits(map[string]core.RouteRateLimit{limitedTenant: {Rate: tenantLimitTestRate, Burst: tenantLimitTestBurst}})
		admin, content := rig.routers(t, limits)
		adminCall, contentCall := rig.limitedCalls()

		takes(t, admin, adminCall, tenantLimitTestBurst, tenantLimitTestBurst)
		takes(t, content, contentCall, tenantLimitTestBurst, tenantLimitTestBurst)

		// The admitted requests gave their address tokens back. The one the
		// tenant's limit refused kept its token.
		takes(t, admin, untenanted("/nope"), tenantLimitTestBurst-1, tenantLimitTestBurst)
		takes(t, content, untenanted("/.well-known/jwks.json"), tenantLimitTestBurst-1, tenantLimitTestBurst)
	})
}

func TestTenantRateLimit_ATenantRefusalStaysChargedToItsAddress(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		limits := newFakeTenantLimits(map[string]core.RouteRateLimit{limitedTenant: {Rate: tenantLimitTestRate, Burst: 1}})
		admin, content := rig.routers(t, limits)
		adminCall, contentCall := rig.limitedCalls()

		for _, tc := range []struct {
			h http.Handler
			c rlCall
		}{{admin, adminCall}, {content, contentCall}} {
			require.Equal(t, http.StatusOK, tc.c.on(tc.h).Code, tc.c.name)
			// Each refusal by the tenant's limit spends an address token, so
			// one credential cannot keep authenticating once those are gone.
			for i := 1; i <= tenantLimitTestBurst; i++ {
				rec := tc.c.on(tc.h)
				require.Equal(t, http.StatusTooManyRequests, rec.Code, "%s: refusal %d", tc.c.name, i)
				require.Equal(t, "1", rec.Header().Get("RateLimit-Limit"), "%s: refusal %d is the tenant's", tc.c.name, i)
			}
			rec := tc.c.on(tc.h)
			require.Equal(t, http.StatusTooManyRequests, rec.Code, tc.c.name)
			assert.Equal(t, fmt.Sprint(tenantLimitTestBurst), rec.Header().Get("RateLimit-Limit"),
				"%s: the address limit refuses once the tenant's refusals spent it", tc.c.name)
		}
		assert.Len(t, limits.refused(), 2*tenantLimitTestBurst, "the root limiter's refusals reach no tenant's history")
	})
}

func TestTenantRateLimit_TheTenantsOwnLimitDecides(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		own := map[string]core.RouteRateLimit{
			limitedTenant: {Rate: tenantLimitTestRate, Burst: 2},
			otherTenant:   {Rate: tenantLimitTestRate, Burst: 2},
		}
		adminCall, contentCall := rig.limitedCalls()
		for _, tc := range []struct {
			router string
			c      rlCall
		}{
			{"admin", adminCall},
			{"content", contentCall},
			{"content", rlCall{"api key", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){header("X-API-Key", "key-tenant-a")}}},
			{"content", rlCall{"rostered host", http.MethodGet, "/api/v1/rl-probe/public", []func(*http.Request){func(r *http.Request) { r.Host = tenantLimitHost }}}},
			{"content", rlCall{"custom path", http.MethodGet, "/hooks/flow", nil}},
			{"content", rlCall{"custom path under /api/v1", http.MethodGet, "/api/v1/flow-hook", nil}},
		} {
			t.Run(tc.c.name, func(t *testing.T) {
				limits := newFakeTenantLimits(own)
				admin, content := rig.routers(t, limits)
				h := map[string]http.Handler{"admin": admin, "content": content}[tc.router]

				takes(t, h, tc.c, 2, 2)
				assert.Len(t, limits.refused(), 1, "the refusal is reported to the resolver's owner")
			})
		}
	})
}

func TestTenantRateLimit_UntenantedRequestsSpendTheGlobalLimit(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		adminCall, contentCall := rig.limitedCalls()
		guess := bearer("lyat_" + strings.Repeat("x", 40))
		rows := []struct {
			router string
			c      rlCall
		}{
			{"admin", rlCall{"admin preflight", http.MethodOptions, "/api/admin/rl-probe/items", []func(*http.Request){preflight}}},
			{"admin", rlCall{"admin token guess", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){guess}}},
			{"admin", rlCall{"admin 404", http.MethodGet, "/nope", nil}},
			{"admin", rlCall{"admin tenant with no limit", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){bearer(rig.sessions[otherTenant])}}},
			{"admin", rlCall{"admin tenant with its limit off", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){bearer(rig.sessions[disabledTenant])}}},
			{"content", rlCall{"content preflight", http.MethodOptions, "/api/v1/rl-probe/items", []func(*http.Request){preflight}}},
			{"content", rlCall{"content admin token", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){guess}}},
			{"content", untenanted("/.well-known/jwks.json")},
			{"content", rlCall{"content 404", http.MethodGet, "/nope", nil}},
			{"content", rlCall{"content tenant with no limit", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){bearer(rig.sessions[otherTenant])}}},
			{"content", rlCall{"content tenant with its limit off", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){bearer(rig.sessions[disabledTenant])}}},
		}
		for _, row := range rows {
			t.Run(row.c.name, func(t *testing.T) {
				limits := newFakeTenantLimits(map[string]core.RouteRateLimit{
					limitedTenant:  {Rate: tenantLimitTestRate, Burst: tenantLimitTestBurst},
					disabledTenant: {Rate: tenantLimitTestRate, Burst: 1},
				})
				admin, content := rig.routers(t, limits)
				h := map[string]http.Handler{"admin": admin, "content": content}[row.router]
				limited := map[string]rlCall{"admin": adminCall, "content": contentCall}[row.router]

				// The limited tenant spends its own allowance first. Its
				// admitted requests leave the address allowance whole, and
				// the one its limit refuses takes one address token.
				takes(t, h, limited, tenantLimitTestBurst, tenantLimitTestBurst)
				takes(t, h, row.c, tenantLimitTestBurst-1, tenantLimitTestBurst)
			})
		}
	})
}

func TestTenantRateLimit_ProbesAreNeverLimited(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		admin, content := rig.routers(t, newFakeTenantLimits(nil))
		for name, h := range map[string]http.Handler{"admin": admin, "content": content} {
			for _, probe := range []string{"/healthz", "/readyz", "/startup"} {
				for i := 1; i <= 50; i++ {
					rec := send(h, http.MethodGet, probe)
					require.NotEqual(t, http.StatusTooManyRequests, rec.Code, "%s %s: probe %d was refused", name, probe, i)
				}
			}
		}

		// A path that only begins with a probe's name is limited. So is an
		// escaped probe name, which the router reads as another path, and
		// any method but GET, which is the only one a probe answers.
		for _, c := range []rlCall{
			untenanted("/healthz-x"),
			untenanted("/health%7a"),
			{"POST /readyz", http.MethodPost, "/readyz", nil},
			{"HEAD /healthz", http.MethodHead, "/healthz", nil},
		} {
			admin, content := rig.routers(t, newFakeTenantLimits(nil))
			takes(t, admin, c, tenantLimitTestBurst, tenantLimitTestBurst)
			takes(t, content, c, tenantLimitTestBurst, tenantLimitTestBurst)
		}
	})
}

func TestTenantRateLimit_AnUnprovenTenantSpendsTheAddressBucket(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		wrongKey, err := auth.Sign("a-different-signing-secret-0123456789abcdef", 3600, uuid.New(), "x@example.com", []string{"admin"}, otherTenant, 0, time.Now())
		require.NoError(t, err)
		rotation := 0
		rotate := func(r *http.Request) {
			rotation++
			r.Header.Set("X-Tenant-ID", fmt.Sprintf("tenant_%d", rotation))
		}
		rows := []struct {
			router string
			c      rlCall
		}{
			{"admin", rlCall{"admin session naming another tenant", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){bearer(rig.sessions[limitedTenant]), header("X-Tenant-ID", otherTenant)}}},
			{"admin", rlCall{"admin anonymous header rotation", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){rotate}}},
			{"admin", rlCall{"admin session signed with another key", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){bearer(wrongKey)}}},
			{"admin", rlCall{"admin unmatched key", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){header("X-API-Key", "key-nobody-holds")}}},
			{"content", rlCall{"content session naming another tenant", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){bearer(rig.sessions[limitedTenant]), header("X-Tenant-ID", otherTenant)}}},
			{"content", rlCall{"content anonymous header rotation", http.MethodGet, "/api/v1/rl-probe/public", []func(*http.Request){rotate}}},
			{"content", rlCall{"content session signed with another key", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){bearer(wrongKey)}}},
			{"content", rlCall{"content unmatched key", http.MethodGet, "/api/v1/rl-probe/items", []func(*http.Request){header("X-API-Key", "key-nobody-holds")}}},
			{"content", rlCall{"content unrostered host", http.MethodGet, "/api/v1/rl-probe/public", []func(*http.Request){func(r *http.Request) { r.Host = "nobody.tenants.test" }}}},
		}
		for _, row := range rows {
			t.Run(row.c.name, func(t *testing.T) {
				// Only the other tenant has a limit of its own, smaller than
				// the global one. Its own request first leaves one token in
				// its bucket and the address bucket whole, so a request
				// charged to its bucket would be refused at the second, with
				// its limit of 2 named.
				limits := newFakeTenantLimits(map[string]core.RouteRateLimit{otherTenant: {Rate: tenantLimitTestRate, Burst: 2}})
				admin, content := rig.routers(t, limits)
				h := map[string]http.Handler{"admin": admin, "content": content}[row.router]

				own := rlCall{"the other tenant's own session", http.MethodGet, "/api/admin/rl-probe/items", []func(*http.Request){bearer(rig.sessions[otherTenant])}}
				if row.router == "content" {
					own.path = "/api/v1/rl-probe/items"
				}
				require.Equal(t, http.StatusOK, own.on(h).Code)

				takes(t, h, row.c, tenantLimitTestBurst, tenantLimitTestBurst)
				assert.Empty(t, limits.refused(), "no request was refused by the other tenant's limit")
			})
		}
	})
}

func TestTenantRateLimit_AStoredLimitAboveTheGlobalIsClamped(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		limits := newFakeTenantLimits(map[string]core.RouteRateLimit{limitedTenant: {Rate: 50, Burst: 100}})
		admin, content := rig.routers(t, limits)
		adminCall, contentCall := rig.limitedCalls()

		takes(t, admin, adminCall, tenantLimitTestBurst, tenantLimitTestBurst)
		takes(t, content, contentCall, tenantLimitTestBurst, tenantLimitTestBurst)
		takes(t, content, untenanted("/.well-known/jwks.json"), tenantLimitTestBurst-1, tenantLimitTestBurst)
	})
}

func TestTenantRateLimit_OneHeaderSetNamesTheLimitCharged(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		limits := newFakeTenantLimits(map[string]core.RouteRateLimit{limitedTenant: {Rate: tenantLimitTestRate, Burst: 2}})
		admin, content := rig.routers(t, limits)
		adminCall, contentCall := rig.limitedCalls()

		for _, tc := range []struct {
			h http.Handler
			c rlCall
		}{{admin, adminCall}, {content, contentCall}} {
			rec := tc.c.on(tc.h)
			require.Equal(t, http.StatusOK, rec.Code, tc.c.name)
			for _, name := range []string{"RateLimit-Limit", "RateLimit-Remaining", "X-RateLimit-Limit", "X-RateLimit-Remaining"} {
				assert.Len(t, rec.Header().Values(name), 1, "%s: one %s", tc.c.name, name)
			}
			assert.Equal(t, "2", rec.Header().Get("RateLimit-Limit"), tc.c.name)
			assert.Equal(t, "1", rec.Header().Get("RateLimit-Remaining"), tc.c.name)
		}
		rec := untenanted("/.well-known/jwks.json").on(content)
		assert.Equal(t, "3", rec.Header().Get("RateLimit-Limit"), "an untenanted request carries the global set")
		assert.Equal(t, "2", rec.Header().Get("RateLimit-Remaining"))
	})
}

func TestTenantRateLimit_ConcurrentTenantRequestsGiveBackOnlyWhatTheyTook(t *testing.T) {
	forEachTenantLimitDialect(t, func(t *testing.T, rig *tenantLimitRig) {
		limits := newFakeTenantLimits(map[string]core.RouteRateLimit{limitedTenant: {Rate: tenantLimitTestRate, Burst: tenantLimitTestBurst}})
		_, content := rig.routers(t, limits)
		_, contentCall := rig.limitedCalls()

		// Two of the three address tokens are spent. Each refusal by the
		// tenant's limit keeps one more, and a give-back of more than was
		// taken shows as an untenanted request served past what is left.
		jwks := untenanted("/.well-known/jwks.json")
		for i := 0; i < 2; i++ {
			require.NotEqual(t, http.StatusTooManyRequests, jwks.on(content).Code)
		}

		var wg sync.WaitGroup
		var mu sync.Mutex
		served := 0
		for i := 0; i < 40; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if contentCall.on(content).Code != http.StatusTooManyRequests {
					mu.Lock()
					served++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		assert.LessOrEqual(t, served, tenantLimitTestBurst, "the tenant's own limit holds under concurrency")
		assert.Positive(t, served)

		left := 1 - len(limits.refused())
		require.GreaterOrEqual(t, left, 0, "only the one address token left can pay for a tenant refusal")
		takes(t, content, jwks, left, tenantLimitTestBurst)
	})
}
