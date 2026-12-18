package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/logging"
	"github.com/lyeve-labs/lyeve-core/pkg/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPoolHealthHandler_NilProvider(t *testing.T) {
	handler := poolHealthHandler(nil)

	req := httptest.NewRequest(http.MethodGet, "/pool/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var body map[string]any
	require.NoError(t, json.NewDecoder(w.Body).Decode(&body))
	assert.Equal(t, true, body["healthy"])
	assert.Contains(t, body["message"], "not configured")
}

// fakePoolHealthProvider returns a fixed snapshot for handler wiring tests.
type fakePoolHealthProvider struct {
	snap observability.PoolHealthSnapshot
}

func (f fakePoolHealthProvider) PoolHealth(context.Context) observability.PoolHealthSnapshot {
	return f.snap
}

func TestPoolHealthHandler_WithProvider(t *testing.T) {
	provider := fakePoolHealthProvider{snap: observability.PoolHealthSnapshot{
		Engine:    "postgres",
		Healthy:   true,
		OpenConns: 5,
		InUse:     2,
	}}
	handler := poolHealthHandler(provider)

	req := httptest.NewRequest(http.MethodGet, "/pool/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

	var body observability.PoolHealthSnapshot
	require.NoError(t, json.NewDecoder(w.Body).Decode(&body))
	assert.Equal(t, "postgres", body.Engine)
	assert.True(t, body.Healthy)
	assert.Equal(t, 5, body.OpenConns)
	assert.Equal(t, 2, body.InUse)
}

// A provider that reports a NaN latency hands the handler a snapshot JSON has
// no number for. Nothing is written before the encoder fails, so the 500 is
// the engine's error envelope, labeled as the JSON it is.
func TestPoolHealthHandler_UnencodableSnapshotAnswersTheErrorEnvelope(t *testing.T) {
	provider := fakePoolHealthProvider{snap: observability.PoolHealthSnapshot{
		Engine:    "postgres",
		Healthy:   true,
		LatencyMs: math.NaN(),
	}}
	handler := poolHealthHandler(provider)

	req := httptest.NewRequest(http.MethodGet, "/pool/health", nil)
	req = req.WithContext(logging.WithRequestID(req.Context(), "req-unencodable-snapshot"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "body = %q", w.Body.String())
	assert.Equal(t, map[string]string{
		"error":      "failed to encode response",
		"code":       "internal_error",
		"request_id": "req-unencodable-snapshot",
	}, body)
}

// A tenant admin reads the pool's counts and whether it is healthy, but never
// another tenant's slug, the driver's ping text or the install's slow SQL. A
// super admin reads all of it.
func TestPoolHealth_TenantAdminViewLeavesOutInstallFacts(t *testing.T) {
	provider := fakePoolHealthProvider{snap: observability.PoolHealthSnapshot{
		Engine:       "postgres",
		Healthy:      false,
		OpenConns:    5,
		InUse:        2,
		MaxOpenConns: 20,
		Errors:       []string{"ping failed: dial tcp 10.0.0.5:5432: connection refused"},
		PerTenant:    map[string]observability.TenantPool{"other-tenant": {ConfiguredPoolSize: 8}},
		SlowQueries: &observability.SlowQuerySnapshot{
			TopByMaxDuration: []observability.SlowQueryRecordSnapshot{{NormalizedSQL: "SELECT * FROM other_tenant_orders WHERE id = ?", Dialect: "postgres", Count: 3}},
			TrackedShapes:    1,
		},
	}}
	router, err := NewAdminRouter(&fakeDB{engine: "postgres", queryRowFactory: newTokenVersionRow}, testConfig(),
		WithLifetime(testLifetime(t)), WithPoolHealthProvider(provider))
	require.NoError(t, err)

	read := func(t *testing.T, role string) map[string]json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/pool/health", nil)
		req.Header.Set("Authorization", "Bearer "+sessionBearer(t, role))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}

	t.Run("admin", func(t *testing.T) {
		body := read(t, "admin")
		assert.JSONEq(t, `false`, string(body["healthy"]))
		assert.JSONEq(t, `5`, string(body["open_connections"]))
		assert.JSONEq(t, `20`, string(body["max_open_connections"]))
		assert.NotContains(t, body, "per_tenant")
		assert.NotContains(t, body, "errors")
		assert.NotContains(t, body, "slow_queries")
	})

	t.Run("super_admin", func(t *testing.T) {
		body := read(t, "super_admin")
		assert.Contains(t, string(body["per_tenant"]), "other-tenant")
		assert.Contains(t, string(body["errors"]), "connection refused")
		assert.Contains(t, string(body["slow_queries"]), "other_tenant_orders")
	})
}
