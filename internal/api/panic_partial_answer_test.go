package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/panicreport"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// A handler that panics after a part of its answer gives the client a cut
// connection on every router, never a complete 200 with half a body. The panic
// is still reported. One that panics before its first byte answers 500, or a
// cut connection when the request asked for an upgrade.
func TestRouters_PanicAfterAPartialAnswerCutsTheConnection(t *testing.T) {
	handlers := map[string]http.HandlerFunc{
		"written": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[1,2`)
			panic("half way")
		},
		"flushed": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[1,2`)
			_ = http.NewResponseController(w).Flush()
			panic("half way")
		},
		"headers": func(w http.ResponseWriter, _ *http.Request) {
			_ = http.NewResponseController(w).Flush()
			panic("half way")
		},
		"nothing": func(http.ResponseWriter, *http.Request) { panic("at the start") },
		"upgrade": func(http.ResponseWriter, *http.Request) { panic("at the start") },
	}
	var routes []core.RouteDecl
	for name, h := range handlers {
		for _, prefix := range []string{"/api/v1/probe/", "/api/admin/probe/"} {
			routes = append(routes, core.RouteDecl{Method: http.MethodGet, Pattern: prefix + name, Handler: h, Group: plugin.GroupPublic})
		}
	}
	lifetime := WithLifetime(testLifetime(t))
	declared := WithPluginRoutes([]plugin.PluginRoutes{{Name: "probe", Routes: routes}})
	apiRouter, err := NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, lifetime, declared)
	require.NoError(t, err)
	adminRouter, err := NewAdminRouter(&fakeDB{engine: "postgres"}, testConfig(), lifetime, declared)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, prefix string
		router       http.Handler
	}{
		{"api", "/api/v1/probe/", apiRouter},
		{"admin", "/api/admin/probe/", adminRouter},
		{"stateless", "/api/v1/probe/", NewStatelessRouter(testConfig(), NewStatelessMode(nil), lifetime, declared)},
	} {
		for name := range handlers {
			t.Run(tc.name+" "+name, func(t *testing.T) {
				var reported atomic.Int32
				panicreport.Set(func(panicreport.Panic) { reported.Add(1) })
				t.Cleanup(func() { panicreport.Set(nil) })
				srv := httptest.NewServer(tc.router)
				defer srv.Close()

				req, err := http.NewRequest(http.MethodGet, srv.URL+tc.prefix+name, http.NoBody)
				require.NoError(t, err)
				req.Header.Set("X-Tenant-ID", core.DefaultTenantSlug)
				if name == "upgrade" {
					req.Header.Set("Connection", "Upgrade")
				}
				res, err := srv.Client().Do(req)
				var body []byte
				if err == nil {
					defer res.Body.Close()
					body, err = io.ReadAll(res.Body)
				}
				if name == "nothing" {
					require.NoError(t, err)
					assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
				} else {
					assert.Error(t, err, "the client read a complete answer: %s", strings.TrimSpace(string(body)))
				}
				assert.EqualValues(t, 1, reported.Load(), "the panic was not reported once")
			})
		}
	}
}
