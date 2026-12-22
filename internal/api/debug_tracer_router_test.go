package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// The debug report carries every query, driver text and stack the request
// produced across the install, so only a super admin gets one. A tenant
// admin who asks gets the route's own answer.
func TestDebugTracer_AnswersOnlyASuperAdmin(t *testing.T) {
	cfg := testConfig()
	cfg.DebugTracer = true
	router, err := NewAdminRouter(&fakeDB{engine: "postgres", queryRowFactory: newTokenVersionRow}, cfg,
		WithLifetime(testLifetime(t)), WithPluginStatus(stubPluginStatusProvider{report: plugin.PluginStatusReport{}}))
	require.NoError(t, err)

	traced := func(t *testing.T, role string) bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/plugins/status", nil)
		req.Header.Set("Authorization", "Bearer "+sessionBearer(t, role))
		req.Header.Set("X-Debug", "true")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Header().Get("X-Debug-Report-ID") != ""
	}

	assert.False(t, traced(t, "admin"), "a tenant admin gets no debug report")
	assert.True(t, traced(t, "super_admin"), "a super admin gets the debug report")
}
