package api

import (
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// redirectProbeRoutes declares one public route under each prefix, so a
// request that passes the redirect reaches a handler on every router.
func redirectProbeRoutes() []plugin.PluginRoutes {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return []plugin.PluginRoutes{{
		Name: "probe",
		Routes: []plugin.RouteDecl{
			{Method: http.MethodGet, Pattern: "/api/v1/redirect-probe", Group: plugin.GroupPublic, Handler: ok},
			{Method: http.MethodGet, Pattern: "/api/admin/redirect-probe", Group: plugin.GroupPublic, Handler: ok},
		},
	}}
}

// probedRouter is a router behind a plain HTTP listener and the probe paths
// it serves.
type probedRouter struct {
	url   string
	paths []string
}

// secureRouters builds every router with secure mode on, the way a
// production engine whose TLS ends at a proxy runs.
func secureRouters(t *testing.T, opts ...RouterOption) map[string]probedRouter {
	t.Helper()
	cfg := testConfig()
	cfg.SecureCookie = true
	opts = append(opts, WithLifetime(testLifetime(t)), WithPluginRoutes(redirectProbeRoutes()))

	admin, err := NewAdminRouter(&fakeDB{engine: "postgres"}, cfg, opts...)
	require.NoError(t, err)
	apiRouter, err := NewAPIRouter(&fakeDB{engine: "postgres"}, cfg, nil, opts...)
	require.NoError(t, err)
	stateless := NewStatelessRouter(cfg, NewStatelessMode(nil), opts...)

	adminPath, apiPath := "/api/admin/redirect-probe", "/api/v1/redirect-probe"
	routers := map[string]probedRouter{}
	for name, r := range map[string]struct {
		h     http.Handler
		paths []string
	}{
		"admin":     {admin, []string{adminPath}},
		"api":       {apiRouter, []string{apiPath}},
		"stateless": {stateless, []string{adminPath, apiPath}},
	} {
		srv := httptest.NewServer(r.h)
		t.Cleanup(srv.Close)
		routers[name] = probedRouter{url: srv.URL, paths: r.paths}
	}
	return routers
}

// plainStatus sends one plain HTTP request to every probe path of router and
// returns the status of each, without following a redirect.
func plainStatus(t *testing.T, router probedRouter, mark func(*http.Request)) map[string]int {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	got := map[string]int{}
	for _, path := range router.paths {
		req, err := http.NewRequest(http.MethodGet, router.url+path, nil)
		require.NoError(t, err)
		mark(req)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		got[path] = resp.StatusCode
	}
	return got
}

func assertEveryStatus(t *testing.T, routers map[string]probedRouter, mark func(*http.Request), want int, why string) {
	t.Helper()
	for name, router := range routers {
		for path, status := range plainStatus(t, router, mark) {
			assert.Equal(t, want, status, "%s router, %s: %s", name, path, why)
		}
	}
}

func TestHTTPSRedirect_EnginesOwnMarkedCallReachesTheHandler(t *testing.T) {
	routers := secureRouters(t)
	assertEveryStatus(t, routers, apimw.MarkLoopback, http.StatusOK,
		"the engine's own call over plain HTTP must reach the handler")
}

func TestHTTPSRedirect_UnmarkedPlainCallIsRedirected(t *testing.T) {
	routers := secureRouters(t)
	assertEveryStatus(t, routers, func(*http.Request) {}, http.StatusMovedPermanently,
		"a plain HTTP call with no mark must be redirected")
}

func TestHTTPSRedirect_WrongOrEmptyMarkIsRedirected(t *testing.T) {
	routers := secureRouters(t)
	for name, value := range map[string]string{
		"wrong":                  "not-the-process-mark",
		"empty":                  "",
		"another process's mark": rand.Text(),
	} {
		t.Run(name, func(t *testing.T) {
			assertEveryStatus(t, routers, func(req *http.Request) { req.Header.Set(apimw.LoopbackHeader, value) },
				http.StatusMovedPermanently, "a mark this process did not draw must be redirected")
		})
	}
}

// With proxies declared and loopback not among them, the engine strips the
// scheme claim its own call carries, so only the mark can let it through.
func TestHTTPSRedirect_MarkedCallPassesWhenTrustedProxiesExcludeLoopback(t *testing.T) {
	_, proxyNet, err := net.ParseCIDR("10.0.0.0/8")
	require.NoError(t, err)
	routers := secureRouters(t, WithTrustedProxies(apimw.TrustedProxies{proxyNet}))

	assertEveryStatus(t, routers, func(req *http.Request) {
		apimw.MarkLoopback(req)
		req.Header.Set("X-Forwarded-Proto", "https")
	}, http.StatusOK, "a marked call must pass after its scheme claim is stripped")
	assertEveryStatus(t, routers, func(req *http.Request) { req.Header.Set("X-Forwarded-Proto", "https") },
		http.StatusMovedPermanently, "an unmarked scheme claim from an undeclared peer must still be redirected")
}

// A proxy on the engine's own host forwards an outside client's request from
// the engine's address. The client's address replaces the proxy's before the
// mark is read, so a mark that client learned still earns it the redirect.
func TestHTTPSRedirect_MarkedCallFromAForwardedClientIsRedirected(t *testing.T) {
	_, loopbackNet, err := net.ParseCIDR("127.0.0.0/8")
	require.NoError(t, err)
	routers := secureRouters(t, WithTrustedProxies(apimw.TrustedProxies{loopbackNet}))

	assertEveryStatus(t, routers, func(req *http.Request) {
		apimw.MarkLoopback(req)
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
	}, http.StatusMovedPermanently, "a marked call from an outside client must be redirected")
}
