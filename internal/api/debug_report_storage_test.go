package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Only a super admin may read a debug report, and an admin of the tenant it
// was made in reads that tenant's captures and stored replays. So a request
// answered with a report keeps no body in a capture, and reaches the slot that
// would store the report marked. Any other request is kept as before.
func TestDebugReport_IsNeverStored(t *testing.T) {
	routers := []struct {
		name, prefix string
		// path is a route the report can replace the answer of. On the admin
		// router those are the engine's own, never a plugin's.
		path string
		// slotSeesReport is whether the idempotency slot is mounted outside
		// the report. On the API router it is inside, and stores the route's
		// own answer.
		slotSeesReport bool
		build          func(t *testing.T, tracer bool, opts ...RouterOption) http.Handler
	}{
		{"admin", "/api/admin", "/api/admin/schemas/import", true, func(t *testing.T, tracer bool, opts ...RouterOption) http.Handler {
			cfg := testConfig()
			cfg.DebugTracer = tracer
			h, err := NewAdminRouter(&fakeDB{engine: "postgres", queryFactory: newTokenVersionRows}, cfg, opts...)
			require.NoError(t, err)
			return h
		}},
		{"api", "/api/v1", "/api/v1/widgets/7", false, func(t *testing.T, tracer bool, opts ...RouterOption) http.Handler {
			cfg := testConfig()
			cfg.DebugTracer = tracer
			h, err := NewAPIRouter(&fakeDB{engine: "postgres", queryFactory: newTokenVersionRows}, cfg, nil, opts...)
			require.NoError(t, err)
			return h
		}},
	}
	for _, rt := range routers {
		for _, tc := range []struct {
			name       string
			role       string
			header     string
			tracer     bool
			wantReport bool
		}{
			{"a super admin asks", "super_admin", "true", true, true},
			{"a tenant admin asks", "admin", "true", true, false},
			{"a super admin does not ask", "super_admin", "", true, false},
			{"the tracer is off", "super_admin", "true", false, false},
		} {
			t.Run(rt.name+"/"+tc.name, func(t *testing.T) {
				sink := &memorySink{}
				var marked, reached bool
				slot := func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						reached, marked = true, core.IsSensitiveRoute(r.Context())
						next.ServeHTTP(w, r)
					})
				}
				h := rt.build(t, tc.tracer,
					WithLifetime(testLifetime(t)),
					WithPluginRoutes(sensitiveProbeRoutes(rt.prefix)),
					WithRequestCapture(sink),
					WithIdempotencyMiddleware(slot),
				)

				req := httptest.NewRequest(http.MethodPost, rt.path, strings.NewReader(`{"title":"a"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "one")
				req.Header.Set("Authorization", "Bearer "+sessionBearer(t, tc.role))
				if tc.header != "" {
					req.Header.Set("X-Debug", tc.header)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				require.Equal(t, tc.wantReport, rec.Header().Get("X-Debug-Report-ID") != "")
				assert.Equal(t, !tc.wantReport, sink.bodiesStored(t, rt.path))
				require.True(t, reached)
				assert.Equal(t, tc.wantReport && rt.slotSeesReport, marked)
			})
		}
	}
}
