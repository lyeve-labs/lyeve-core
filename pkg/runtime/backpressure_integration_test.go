// Integration tests for backpressure middleware wiring:
// adapter -> middleware -> chi router -> HTTP response.
// Pool state is simulated: no real database is needed.
package runtime

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mw "github.com/lyeve-labs/lyeve-core/internal/middleware"
)

// A pool with nine of its ten connections busy is not overloaded while they
// keep moving, so requests are served and the occupancy is only reported.
func TestBackpressureWired_FullPoolIsServed(t *testing.T) {
	bp, err := mw.Backpressure(mw.BackpressureConfig{
		MaxInflight:    100,
		TenantQuotaPct: 1.0,
		PoolStats: func() mw.PoolStats {
			return mw.PoolStats{MaxOpenConnections: 10, OpenConnections: 9, InUse: 9}
		},
		PoolPollInterval: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer bp.Stop()
	require.Eventually(t, func() bool { return bp.Stats().PoolPressure == 0.9 }, 2*time.Second, 5*time.Millisecond)

	r := chi.NewRouter()
	r.Use(bp.Middleware)
	r.Get("/api/v1/content", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	for _, path := range []string{"/api/v1/content", "/healthz"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusOK, rec.Code, path)
	}
	assert.False(t, bp.Stats().Shedding)
}

func TestBackpressureWired_DisabledByDefault(t *testing.T) {
	// When AcquireWaits is nil, queue-aware shedding is inactive.
	bp, err := mw.Backpressure(mw.BackpressureConfig{
		MaxInflight:    100,
		TenantQuotaPct: 1.0,
	})
	require.NoError(t, err)
	defer bp.Stop()

	r := chi.NewRouter()
	r.Use(bp.Middleware)
	r.Get("/api/v1/content", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/content", nil)
	r.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, bp.Stats().Shedding)
}

func TestBackpressure_AdapterPoolStatsMapping(t *testing.T) {
	// Verify the poolStatsAdapter correctly maps database/sql.DBStats fields
	// into middleware.PoolStats.
	sqlStats := func() sql.DBStats {
		return sql.DBStats{
			MaxOpenConnections: 50,
			OpenConnections:    30,
			InUse:              25,
			WaitCount:          3,
			WaitDuration:       150 * time.Millisecond,
		}
	}
	adapter := poolStatsAdapter(sqlStats)
	result := adapter()

	assert.Equal(t, 50, result.MaxOpenConnections)
	assert.Equal(t, 30, result.OpenConnections)
	assert.Equal(t, 25, result.InUse)
	assert.Equal(t, int64(3), result.WaitCount)
	assert.Equal(t, 150*time.Millisecond, result.WaitDuration)
}
