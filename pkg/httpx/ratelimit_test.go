package httpx

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A limit that never refills has no window, so taking the set removes the
// policy an earlier limiter wrote rather than leaving it beside other values.
func TestOfferRateLimitHeaders_DropsTheEarlierPolicyWhenTheNewSetHasNone(t *testing.T) {
	h := http.Header{}
	SetRateLimitHeaders(h, RateLimit{Limit: 100, Remaining: 60, ResetAt: time.Unix(2000, 0), Window: 2})
	OfferRateLimitHeaders(h, RateLimit{Limit: 3, Remaining: 2, ResetAt: time.Unix(1000, 0)})

	assert.Equal(t, "2", h.Get("RateLimit-Remaining"))
	assert.Equal(t, "1000", h.Get("RateLimit-Reset"))
	assert.Empty(t, h.Values("RateLimit-Policy"))
}

// Reset is whole seconds rounded up, so a reset 1 ns into a second names the
// next one.
func TestSetRateLimitHeaders_RoundsResetUp(t *testing.T) {
	h := http.Header{}
	SetRateLimitHeaders(h, RateLimit{Limit: 5, Remaining: 4, ResetAt: time.Unix(1000, 1), Window: 900})

	assert.Equal(t, "1001", h.Get("RateLimit-Reset"))
	assert.Equal(t, "1001", h.Get("X-RateLimit-Reset"))
	assert.Equal(t, "5;w=900", h.Get("RateLimit-Policy"))
}
