package httpx

import (
	"math"
	"net/http"
	"strconv"
	"time"
)

// RateLimit is what one limiter knows about a caller once it has counted a
// request.
type RateLimit struct {
	// Limit is the allowance a caller holds when the limiter is full.
	Limit int
	// Remaining is what the caller has left after this request.
	Remaining int
	// ResetAt is when the whole allowance is back.
	ResetAt time.Time
	// Window is how long the limiter takes to refill Limit, named in
	// RateLimit-Policy in whole seconds rounded up. Zero or less, or more
	// than math.MaxInt32 seconds, means no window, and the response then
	// carries no RateLimit-Policy.
	Window time.Duration
}

// OfferRateLimitHeaders writes rl as the response's rate-limit headers when
// rl is the limit nearest to refusing. Several limiters can count one
// request, and a client backs off by one set of headers, so the set already
// on the response stays unless rl has fewer requests left. On a tie the set
// whose Reset is later wins, compared in the whole seconds the header names,
// so Reset says when every limit that counted the request is full again. On
// a full tie the earlier writer keeps it. A limiter that refuses the request
// writes its own set with SetRateLimitHeaders instead.
func OfferRateLimitHeaders(h http.Header, rl RateLimit) {
	if cur, err := strconv.Atoi(h.Get("RateLimit-Remaining")); err == nil {
		if cur < rl.Remaining {
			return
		}
		if cur == rl.Remaining {
			if reset, err := strconv.ParseInt(h.Get("RateLimit-Reset"), 10, 64); err == nil && reset >= resetSeconds(rl.ResetAt) {
				return
			}
		}
	}
	SetRateLimitHeaders(h, rl)
}

// SetRateLimitHeaders writes rl as the response's rate-limit headers, all of
// them, so the response never mixes the values of two limiters. Reset is a
// Unix timestamp rounded up: a truncated one names a second already under
// way, and a client that waits for it is refused again.
func SetRateLimitHeaders(h http.Header, rl RateLimit) {
	limit := strconv.Itoa(rl.Limit)
	remaining := strconv.Itoa(rl.Remaining)
	resetStr := strconv.FormatInt(resetSeconds(rl.ResetAt), 10)

	h.Set("RateLimit-Limit", limit)
	h.Set("RateLimit-Remaining", remaining)
	h.Set("RateLimit-Reset", resetStr)
	h.Set("X-RateLimit-Limit", limit)
	h.Set("X-RateLimit-Remaining", remaining)
	h.Set("X-RateLimit-Reset", resetStr)
	// The window is rounded to the microsecond before the ceiling, so float
	// error in a computed window (143 at 11 per 604800 s comes out a hair over
	// 7862400 s) does not name the next second.
	if rl.Limit > 0 && rl.Window > 0 && rl.Window <= math.MaxInt32*time.Second {
		w := int64((rl.Window.Round(time.Microsecond) + time.Second - 1) / time.Second)
		h.Set("RateLimit-Policy", limit+";w="+strconv.FormatInt(w, 10))
	} else {
		h.Del("RateLimit-Policy")
	}
}

// resetSeconds is the Unix second RateLimit-Reset names for t, rounded up.
func resetSeconds(t time.Time) int64 {
	if t.Nanosecond() != 0 {
		return t.Unix() + 1
	}
	return t.Unix()
}
