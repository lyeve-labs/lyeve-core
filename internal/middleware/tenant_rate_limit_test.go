package middleware

import (
	"context"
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
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/healthz", nil))
	require.Equal(t, http.StatusOK, rec.Code, "HEAD asks a probe too")

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/healthz-x"},
		{http.MethodGet, "/health%7a"},
		{http.MethodPost, "/readyz"},
	} {
		h := RateLimiter(0.001, 1)(http.HandlerFunc(okHandler))
		for i, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			assert.Equal(t, want, rec.Code, "%s %s request %d", tc.method, tc.path, i+1)
		}
	}
}

// A request its tenant's limit refuses keeps the address token it took, so
// refusals from one credential end in the address limit's own refusal.
func TestTenantRateLimit_ARefusedRequestKeepsItsAddressToken(t *testing.T) {
	withTenant := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tenantKey{}, "acme")))
		})
	}
	h := RateLimiter(0.001, 3)(withTenant(TenantRateLimit(fixedTenantLimit{Rate: 0.001, Burst: 1}, 0.001, 3)(http.HandlerFunc(okHandler))))
	serve := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/me", nil))
		return rec
	}
	require.Equal(t, http.StatusOK, serve().Code)
	for i := 1; i <= 3; i++ {
		rec := serve()
		require.Equal(t, http.StatusTooManyRequests, rec.Code)
		require.Equal(t, "1", rec.Header().Get("RateLimit-Limit"), "refusal %d is the tenant's", i)
	}
	rec := serve()
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "3", rec.Header().Get("RateLimit-Limit"), "the address limit refuses once the tenant's refusals spent it")
}
