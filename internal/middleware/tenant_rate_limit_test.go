package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// fixedTenantLimit gives every tenant the same limit.
type fixedTenantLimit core.RouteRateLimit

func (f fixedTenantLimit) TenantRateLimit(string, string) (core.RouteRateLimit, bool) {
	return core.RouteRateLimit(f), true
}

func (fixedTenantLimit) TenantRateLimitRefused(core.TenantRateLimitRefusal) {}

// A reservation goes back to its bucket once, however often it is settled.
func TestTenantRateLimit_AReservationIsGivenBackOnce(t *testing.T) {
	b := &tokenBucket{tokens: 0}
	rv := &reservation{bucket: b, burst: 3}
	rv.giveBack()
	rv.giveBack()
	assert.InDelta(t, 1, b.tokens, 1e-9)

	full := &tokenBucket{tokens: 3}
	(&reservation{bucket: full, burst: 3}).giveBack()
	assert.InDelta(t, 3, full.tokens, 1e-9, "a give-back never fills a bucket past its burst")
}

// A probe is never refused, and a path that only starts with a probe's name
// is limited like any other.
func TestRateLimiter_ExemptsProbesByExactPath(t *testing.T) {
	h := RateLimiter(0.001, 1)(http.HandlerFunc(okHandler))
	for i := 0; i < 5; i++ {
		for _, probe := range []string{"/healthz", "/readyz", "/startup"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, probe, nil))
			require.Equal(t, http.StatusOK, rec.Code, probe)
		}
	}
	for i, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz-x", nil))
		assert.Equal(t, want, rec.Code, "request %d", i+1)
	}
}
