package httpx

import (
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
	// RateLimit-Policy in whole seconds rounded up. Zero or less means it
	// never refills, and the response then carries no RateLimit-Policy.
	Window time.Duration
}

// OfferRateLimitHeaders writes rl as the response's rate-limit headers when
// rl is the limit nearest to refusing. Several limiters can count one
// request, and a client backs off by one set of headers, so the set already
// on the response stays unless rl has fewer requests left. On a tie the
// earlier writer keeps it. A limiter that refuses the request writes its own
// set with SetRateLimitHeaders instead.
func OfferRateLimitHeaders(h http.Header, rl RateLimit) {
	if cur, err := strconv.Atoi(h.Get("RateLimit-Remaining")); err == nil && cur <= rl.Remaining {
		return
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
	reset := rl.ResetAt.Unix()
	if rl.ResetAt.Nanosecond() != 0 {
		reset++
	}
	resetStr := strconv.FormatInt(reset, 10)

	h.Set("RateLimit-Limit", limit)
	h.Set("RateLimit-Remaining", remaining)
	h.Set("RateLimit-Reset", resetStr)
	h.Set("X-RateLimit-Limit", limit)
	h.Set("X-RateLimit-Remaining", remaining)
	h.Set("X-RateLimit-Reset", resetStr)
	if rl.Limit > 0 && rl.Window > 0 {
		w := int64((rl.Window + time.Second - 1) / time.Second)
		h.Set("RateLimit-Policy", limit+";w="+strconv.FormatInt(w, 10))
	} else {
		h.Del("RateLimit-Policy")
	}
}
