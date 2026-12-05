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

// Two limits with the same count left: the one whose allowance is back later
// takes the set, so Reset names when every limit that counted the request is
// full again. A Reset 1 ns into a second rounds up the way the header does,
// so it is later than the whole second before it.
func TestOfferRateLimitHeaders_TieTakesTheSetThatResetsLater(t *testing.T) {
	for _, later := range []time.Time{time.Unix(1060, 0), time.Unix(1003, 1)} {
		h := http.Header{}
		SetRateLimitHeaders(h, RateLimit{Limit: 3, Remaining: 2, ResetAt: time.Unix(1003, 0), Window: 3 * time.Second})
		OfferRateLimitHeaders(h, RateLimit{Limit: 3, Remaining: 2, ResetAt: later, Window: time.Minute})

		assert.Equal(t, "2", h.Get("RateLimit-Remaining"), later)
		assert.Equal(t, "3;w=60", h.Get("RateLimit-Policy"), later)
		assert.Equal(t, h.Get("RateLimit-Reset"), h.Get("X-RateLimit-Reset"), later)
		assert.NotEqual(t, "1003", h.Get("RateLimit-Reset"), later)
	}
}

// On a tie, a Reset that is sooner, or the same once rounded up, leaves the
// earlier set whole.
func TestOfferRateLimitHeaders_TieKeepsTheSetWhenTheNewResetIsNotLater(t *testing.T) {
	for _, reset := range []time.Time{time.Unix(1002, 0), time.Unix(1003, 0), time.Unix(1002, 1)} {
		h := http.Header{}
		SetRateLimitHeaders(h, RateLimit{Limit: 9, Remaining: 2, ResetAt: time.Unix(1003, 0), Window: 30 * time.Second})
		OfferRateLimitHeaders(h, RateLimit{Limit: 3, Remaining: 2, ResetAt: reset, Window: 3 * time.Second})

		assert.Equal(t, "9", h.Get("RateLimit-Limit"), reset)
		assert.Equal(t, "1003", h.Get("RateLimit-Reset"), reset)
		assert.Equal(t, "9;w=30", h.Get("RateLimit-Policy"), reset)
	}
}

// Fewer requests left decides before Reset does: a limit nearer to refusing
// takes the set even when it is back sooner, and one further from refusing
// never takes it, however late it is back.
func TestOfferRateLimitHeaders_FewerRemainingWinsWhateverTheReset(t *testing.T) {
	h := http.Header{}
	SetRateLimitHeaders(h, RateLimit{Limit: 60, Remaining: 5, ResetAt: time.Unix(1060, 0), Window: time.Minute})
	OfferRateLimitHeaders(h, RateLimit{Limit: 3, Remaining: 1, ResetAt: time.Unix(1002, 0), Window: 3 * time.Second})
	assert.Equal(t, "1", h.Get("RateLimit-Remaining"))
	assert.Equal(t, "1002", h.Get("RateLimit-Reset"))

	OfferRateLimitHeaders(h, RateLimit{Limit: 10, Remaining: 4, ResetAt: time.Unix(9000, 0), Window: time.Hour})
	assert.Equal(t, "1", h.Get("RateLimit-Remaining"))
	assert.Equal(t, "1002", h.Get("RateLimit-Reset"))
	assert.Equal(t, "3;w=3", h.Get("RateLimit-Policy"))
}
