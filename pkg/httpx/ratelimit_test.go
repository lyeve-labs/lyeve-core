package httpx

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A limit that never refills has no window, so taking the set removes the
// policy an earlier limiter wrote rather than leaving it beside other values.
func TestOfferRateLimitHeaders_DropsTheEarlierPolicyWhenTheNewSetHasNone(t *testing.T) {
	h := http.Header{}
	SetRateLimitHeaders(h, RateLimit{Limit: 100, Remaining: 60, ResetAt: time.Unix(2000, 0), Window: 2 * time.Second})
	OfferRateLimitHeaders(h, RateLimit{Limit: 3, Remaining: 2, ResetAt: time.Unix(1000, 0)})

	assert.Equal(t, "2", h.Get("RateLimit-Remaining"))
	assert.Equal(t, "1000", h.Get("RateLimit-Reset"))
	assert.Empty(t, h.Values("RateLimit-Policy"))
}

// Reset is whole seconds rounded up, so a reset 1 ns into a second names the
// next one.
func TestSetRateLimitHeaders_RoundsResetUp(t *testing.T) {
	h := http.Header{}
	SetRateLimitHeaders(h, RateLimit{Limit: 5, Remaining: 4, ResetAt: time.Unix(1000, 1), Window: 900 * time.Second})

	assert.Equal(t, "1001", h.Get("RateLimit-Reset"))
	assert.Equal(t, "1001", h.Get("X-RateLimit-Reset"))
	assert.Equal(t, "5;w=900", h.Get("RateLimit-Policy"))
}

// The window names whole seconds rounded up, so a burst that refills in 1.5 s
// spans 2. Float error under half a microsecond does not round up, and a
// window that never refills, or one past math.MaxInt32 seconds, names no
// policy rather than one that wrapped negative.
func TestSetRateLimitHeaders_RoundsTheWindowUp(t *testing.T) {
	for _, tc := range []struct {
		window time.Duration
		want   string
	}{
		{1500 * time.Millisecond, "10;w=2"},
		{900 * time.Second, "10;w=900"},
		{7862400*time.Second + 1, "10;w=7862400"},
		{7862400*time.Second + time.Microsecond, "10;w=7862401"},
		{math.MaxInt32 * time.Second, "10;w=2147483647"},
		{math.MaxInt32*time.Second + 1, ""},
		{math.MaxInt64, ""},
		{0, ""},
		{-time.Second, ""},
	} {
		h := http.Header{}
		SetRateLimitHeaders(h, RateLimit{Limit: 10, Remaining: 9, ResetAt: time.Unix(1000, 0), Window: tc.window})
		assert.Equal(t, tc.want, h.Get("RateLimit-Policy"), tc.window)
	}
}
