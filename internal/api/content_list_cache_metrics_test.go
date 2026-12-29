package api

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/metrics"
)

// The list cache counters the metrics endpoint serves move with the store an
// install builds: the first read of a page misses and the second hits.
func TestContentStore_ListCacheCountersMove(t *testing.T) {
	metrics.Init()
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		hits := counted(t, metrics.ContentListCacheHits)
		misses := counted(t, metrics.ContentListCacheMisses)

		for range 2 {
			_, err := fx.content.store.List(fx.ctx, "notes", 10, 0, nil)
			require.NoError(t, err)
		}

		assert.Equal(t, misses+1, counted(t, metrics.ContentListCacheMisses))
		assert.Equal(t, hits+1, counted(t, metrics.ContentListCacheHits))
	})
}

// counted answers what c has counted.
func counted(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}
