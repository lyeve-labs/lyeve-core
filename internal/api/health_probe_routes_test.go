package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An orchestrator's probes carry no token, so both routers answer them ahead
// of authentication. A router built without a registry mounts neither.
func TestHealthProbeRoutes_AnswerWithoutAToken(t *testing.T) {
	build := map[string]func(...RouterOption) (http.Handler, error){
		"admin": func(opts ...RouterOption) (http.Handler, error) {
			return NewAdminRouter(&fakeDB{engine: "postgres"}, testConfig(), opts...)
		},
		"api": func(opts ...RouterOption) (http.Handler, error) {
			return NewAPIRouter(&fakeDB{engine: "postgres"}, testConfig(), nil, opts...)
		},
	}
	for name, router := range build {
		t.Run(name, func(t *testing.T) {
			with, err := router(WithLifetime(testLifetime(t)), WithHealthProbes(NewProbeRegistry()))
			require.NoError(t, err)
			without, err := router(WithLifetime(testLifetime(t)))
			require.NoError(t, err)
			for _, path := range []string{"/healthz", "/readyz"} {
				rec := httptest.NewRecorder()
				with.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				assert.Equal(t, http.StatusOK, rec.Code, "%s: %s", path, rec.Body.String())

				rec = httptest.NewRecorder()
				without.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				assert.Equal(t, http.StatusNotFound, rec.Code, path)
			}
		})
	}
}
