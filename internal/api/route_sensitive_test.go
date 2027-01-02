package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/observability"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// memorySink keeps every capture entry, for a test that reads what was stored.
type memorySink struct {
	mu      sync.Mutex
	entries []observability.CaptureEntry
}

func (s *memorySink) Capture(e observability.CaptureEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
	return nil
}

// bodiesStored reports whether the last entry for path kept either body.
func (s *memorySink) bodiesStored(t *testing.T, path string) bool {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.entries) - 1; i >= 0; i-- {
		if e := s.entries[i]; e.URL == path {
			return len(e.RequestBody) > 0 || len(e.ResponseBody) > 0
		}
	}
	t.Fatalf("nothing was captured for %s; the request itself must be recorded", path)
	return false
}

// refuseMarked stands in for a plugin middleware that refuses a request
// before routing, as a firewall does.
func refuseMarked(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Refuse") != "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"refused"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func sensitiveProbeRoutes(prefix string) []plugin.PluginRoutes {
	echo := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"secret":"shown-once"}`))
	})
	return []plugin.PluginRoutes{{Name: "probe", Routes: []plugin.RouteDecl{
		{Method: http.MethodPost, Pattern: prefix + "/widgets/{id}/secret", Group: plugin.GroupAuth, Handler: echo, Sensitive: true},
		{Method: http.MethodPost, Pattern: prefix + "/widgets/{id}", Group: plugin.GroupAuth, Handler: echo},
		{Method: http.MethodPost, Pattern: prefix + "/open-widgets/secret", Group: plugin.GroupPublic, Handler: echo, Sensitive: true},
	}}}
}

// A route that declares its bodies sensitive keeps them out of the capture on
// both routers, including when a middleware refuses the request before it is
// routed. A route beside it that declares nothing is captured in full.
func TestSensitiveRoute_BodiesStayOutOfTheCapture(t *testing.T) {
	type build func(t *testing.T, opts ...RouterOption) http.Handler
	admin := func(t *testing.T, opts ...RouterOption) http.Handler {
		h, err := NewAdminRouter(&fakeDB{engine: "postgres"}, testConfig(), append(opts, WithLifetime(testLifetime(t)))...)
		require.NoError(t, err)
		return h
	}
	api := func(t *testing.T, opts ...RouterOption) http.Handler {
		h, err := NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, append(opts, WithLifetime(testLifetime(t)))...)
		require.NoError(t, err)
		return h
	}
	for _, rt := range []struct {
		name   string
		prefix string
		build  build
	}{
		{"admin", "/api/admin", admin},
		{"api", "/api/v1", api},
	} {
		t.Run(rt.name, func(t *testing.T) {
			sink := &memorySink{}
			h := rt.build(t,
				WithPluginRoutes(sensitiveProbeRoutes(rt.prefix)),
				WithRequestCapture(sink),
				WithMiddleware(refuseMarked),
			)
			send := func(path string, refused bool) {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"code":"123456"}`))
				req.Header.Set("Content-Type", "application/json")
				if refused {
					req.Header.Set("X-Refuse", "1")
				}
				h.ServeHTTP(httptest.NewRecorder(), req)
			}

			cases := []struct {
				name    string
				path    string
				refused bool
				stored  bool
			}{
				{"sensitive", rt.prefix + "/widgets/7/secret", false, false},
				{"sensitive refused before routing", rt.prefix + "/widgets/8/secret", true, false},
				{"sensitive public", rt.prefix + "/open-widgets/secret", false, false},
				{"undeclared sibling", rt.prefix + "/widgets/7", false, true},
				{"undeclared sibling refused before routing", rt.prefix + "/widgets/8", true, true},
			}
			for _, c := range cases {
				send(c.path, c.refused)
				require.Equal(t, c.stored, sink.bodiesStored(t, c.path), c.name)
			}
		})
	}
}

// The routes of a data subject take and answer a person's data, and a capture
// plugin need not know them, so the engine hands it none of their bodies.
func TestRequestCapture_SubjectRoutesKeepNoBodies(t *testing.T) {
	sink := &memorySink{}
	h, err := NewAdminRouter(&fakeDB{engine: "postgres"}, testConfig(),
		WithLifetime(testLifetime(t)), WithRequestCapture(sink))
	require.NoError(t, err)
	for _, path := range []string{"/api/admin/gdpr/export", "/api/admin/gdpr/erase", "/api/admin/gdpr/subject-digests"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"identifier":"ada@example.com","all_tenants":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code, path)
		require.False(t, sink.bodiesStored(t, path), path)
	}
}

// A body sent one slash, one letter or one method off a route that takes a
// secret carries that secret, so a request no route matches is captured
// without its bodies, whatever the routes beside it declare.
func TestRequestCapture_UnmatchedRequestKeepsNoBodies(t *testing.T) {
	undeclared := func(prefix string) []plugin.PluginRoutes {
		sets := sensitiveProbeRoutes(prefix)
		for i := range sets[0].Routes {
			sets[0].Routes[i].Sensitive = false
		}
		return sets
	}
	for _, rt := range []struct {
		name, prefix string
		build        func(opts ...RouterOption) (http.Handler, error)
	}{
		{"admin", "/api/admin", func(opts ...RouterOption) (http.Handler, error) {
			return NewAdminRouter(&fakeDB{engine: "postgres"}, testConfig(), opts...)
		}},
		{"api", "/api/v1", func(opts ...RouterOption) (http.Handler, error) {
			return NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, opts...)
		}},
	} {
		for name, routes := range map[string][]plugin.PluginRoutes{
			"declared": sensitiveProbeRoutes(rt.prefix), "nothing declared": undeclared(rt.prefix),
		} {
			t.Run(rt.name+"/"+name, func(t *testing.T) {
				sink := &memorySink{}
				h, err := rt.build(WithLifetime(testLifetime(t)), WithPluginRoutes(routes), WithRequestCapture(sink))
				require.NoError(t, err)
				for _, c := range []struct {
					name, method, path string
					status             int
					stored             bool
				}{
					{"trailing slash", http.MethodPost, "/widgets/7/secret/", http.StatusNotFound, false},
					{"mistyped", http.MethodPost, "/widgets/7/sercet", http.StatusNotFound, false},
					{"another method", http.MethodPut, "/widgets/7/secret", http.StatusMethodNotAllowed, false},
					{"matched", http.MethodPost, "/widgets/7", http.StatusUnauthorized, true},
				} {
					req := httptest.NewRequest(c.method, rt.prefix+c.path, strings.NewReader(`{"dsn":"postgres://u:hunter2@h/db"}`))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					require.Equal(t, c.status, rec.Code, c.name)
					require.Equal(t, c.stored, sink.bodiesStored(t, rt.prefix+c.path), c.name)
				}
			})
		}
	}
}

// A path a plugin claims is served without a route of the engine's. It is not
// a mistake, so its bodies are captured like those of any served request.
func TestRequestCapture_ClaimedPathKeepsItsBodies(t *testing.T) {
	sink := &memorySink{}
	h, err := NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil,
		WithLifetime(testLifetime(t)), WithRequestCapture(sink),
		WithCustomRoutes(tenantPaths{"/hooks/order": core.DefaultTenantSlug, "/api/v1/orders/sync": core.DefaultTenantSlug}))
	require.NoError(t, err)
	for _, path := range []string{"/hooks/order", "/api/v1/orders/sync"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"order":7}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code, path)
		require.True(t, sink.bodiesStored(t, path), path)
	}
}

// With no route declaring anything, the idempotency slot pays for no lookup.
func TestSensitiveRoutes_NilWhenNothingIsDeclared(t *testing.T) {
	routes := sensitiveProbeRoutes("/api/v1")
	for i := range routes[0].Routes {
		routes[0].Routes[i].Sensitive = false
	}
	require.Nil(t, sensitiveRoutes(nil, routes))
	require.Nil(t, sensitiveRoutes(nil, nil))
}

// The idempotency slot meets a request for a credential route marked, on every
// router: a route that declares it, and the engine's own. A route beside it
// that declares nothing arrives unmarked, and so does a path no route serves.
func TestSensitiveRoute_ReachesTheIdempotencySlotMarked(t *testing.T) {
	type probe struct {
		path   string
		marked bool
	}
	declared := func(prefix string) []probe {
		return []probe{
			{prefix + "/widgets/7/secret", true},
			{prefix + "/open-widgets/secret", true},
			{prefix + "/widgets/7", false},
			{prefix + "/no-such-route", false},
		}
	}
	routers := []struct {
		name   string
		prefix string
		build  func(t *testing.T, opts ...RouterOption) http.Handler
		probes []probe
	}{
		{"admin", "/api/admin", func(t *testing.T, opts ...RouterOption) http.Handler {
			h, err := NewAdminRouter(&fakeDB{engine: "postgres"}, testConfig(), opts...)
			require.NoError(t, err)
			return h
		}, append(declared("/api/admin"), probe{"/api/admin/admin-tokens", true}, probe{"/api/admin/gdpr/export", true}, probe{"/api/admin/users", false})},
		{"api", "/api/v1", func(t *testing.T, opts ...RouterOption) http.Handler {
			h, err := NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, opts...)
			require.NoError(t, err)
			return h
		}, append(declared("/api/v1"), probe{"/api/v1/auth/token", true}, probe{"/api/v1/content/posts", false})},
		{"stateless api", "/api/v1", func(_ *testing.T, opts ...RouterOption) http.Handler {
			return NewStatelessRouter(testConfig(), NewStatelessMode(nil), opts...)
		}, declared("/api/v1")},
		{"stateless admin", "/api/admin", func(_ *testing.T, opts ...RouterOption) http.Handler {
			return NewStatelessRouter(testConfig(), NewStatelessMode(nil), opts...)
		}, declared("/api/admin")},
	}
	for _, rt := range routers {
		t.Run(rt.name, func(t *testing.T) {
			seen := map[string]bool{}
			slot := func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					seen[r.URL.Path] = core.IsSensitiveRoute(r.Context())
					w.WriteHeader(http.StatusNoContent)
				})
			}
			h := rt.build(t,
				WithLifetime(testLifetime(t)),
				WithPluginRoutes(sensitiveProbeRoutes(rt.prefix)),
				WithIdempotencyMiddleware(slot),
			)
			for _, p := range rt.probes {
				req := httptest.NewRequest(http.MethodPost, p.path, strings.NewReader(`{}`))
				req.Header.Set("Content-Type", "application/json")
				h.ServeHTTP(httptest.NewRecorder(), req)
				marked, reached := seen[p.path]
				require.True(t, reached, "%s never reached the slot", p.path)
				require.Equal(t, p.marked, marked, p.path)
			}
		})
	}
}
