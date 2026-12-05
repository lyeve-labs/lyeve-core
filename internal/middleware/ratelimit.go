package middleware

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

type tokenBucket struct {
	mu       sync.Mutex
	tokens   float64
	lastFill time.Time
	lastSeen time.Time // updated on every allow() call for LRU eviction
}

// bucketVerdict is a bucket's answer to one request.
type bucketVerdict struct {
	allowed bool
	// limit is the bucket after the request: what is left, and when the
	// whole burst is back.
	limit httpx.RateLimit
	// retryAt is when one request is allowed again, set on a refusal.
	retryAt time.Time
}

// allow spends one token when the bucket holds one.
func (b *tokenBucket) allow(rate float64, burst int) bucketVerdict {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.lastSeen = now
	elapsed := now.Sub(b.lastFill).Seconds()
	b.tokens = math.Min(float64(burst), b.tokens+elapsed*rate)
	b.lastFill = now

	v := bucketVerdict{allowed: b.tokens >= 1}
	if v.allowed {
		b.tokens--
	} else {
		v.retryAt = now.Add(time.Duration((1 - b.tokens) / rate * float64(time.Second)))
	}
	v.limit = httpx.RateLimit{
		Limit:     burst,
		Remaining: max(int(math.Floor(b.tokens)), 0),
		ResetAt:   now.Add(time.Duration((float64(burst) - b.tokens) / rate * float64(time.Second))),
		Window:    policyWindow(rate, burst),
	}
	return v
}

// policyWindow is the whole seconds a bucket takes to refill its burst,
// rounded up. The quotient carries float error (5 / (5.0/900) is a hair over
// 900), so a part in a million of a second does not round up to the next
// second. A bucket that never refills has no window.
func policyWindow(rate float64, burst int) int {
	if rate <= 0 || burst <= 0 {
		return 0
	}
	w := math.Ceil(float64(burst)/rate - 1e-6)
	if w < 1 || w > math.MaxInt32 {
		return 0
	}
	return int(w)
}

// writeRateLimit puts a bucket's verdict on the response and reports whether
// the request may go on. An allowed request offers its headers, which stay
// only when this bucket is the limit nearest to refusing. A refusal writes
// its own set, a Retry-After rounded up and the 429 body.
func writeRateLimit(w http.ResponseWriter, v bucketVerdict) bool {
	h := w.Header()
	if v.allowed {
		httpx.OfferRateLimitHeaders(h, v.limit)
		return true
	}
	httpx.SetRateLimitHeaders(h, v.limit)
	h.Set("Retry-After", strconv.Itoa(retryAfterSeconds(time.Until(v.retryAt))))
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	fmt.Fprintf(w, `{"error":"rate limit exceeded","remaining":0,"limit":%d}`, v.limit.Limit)
	return false
}

// retryAfterSeconds renders a wait as whole seconds, rounded up and never
// below 1. Truncated, it told a client to come back just before its token
// did, and it was refused again.
func retryAfterSeconds(wait time.Duration) int {
	return max(int((wait+time.Second-1)/time.Second), 1)
}

// RateLimiter returns a per-IP token-bucket rate limiter. rate is sustained
// requests/second. Burst is the initial token count. Exceeding clients
// receive HTTP 429 with Retry-After and standard rate-limit headers. A call
// the engine made to itself counts in the bucket LoopbackCaller named for it.
func RateLimiter(rate float64, burst int) func(http.Handler) http.Handler {
	return perKeyRateLimiter(rate, burst, 0, func(r *http.Request) string {
		if k := loopbackBucketFromCtx(r); k != "" {
			return k
		}
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}
		return bucketAddress(ip)
	})
}

// PerTenantRateLimiter returns a per-tenant+IP token-bucket rate limiter.
// Bucket key is "tenant:ip" when the context carries a tenant ID (set by
// TenantHeader). Falls back to IP alone otherwise. A call the engine made to
// itself counts in the bucket LoopbackCaller named for it.
func PerTenantRateLimiter(rate float64, burst int) func(http.Handler) http.Handler {
	return perKeyRateLimiter(rate, burst, 0, func(r *http.Request) string {
		if k := loopbackBucketFromCtx(r); k != "" {
			return k
		}
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}
		ip = bucketAddress(ip)
		tid := TenantIDFromCtx(r)
		if tid == "" {
			return ip
		}
		return tid + ":" + ip
	})
}

// DefaultMaxKeys is the default maximum number of rate-limit buckets in the
// perKeyRateLimiter map. Once reached, the least-recently-used bucket is
// evicted on each new-key insert, preventing unbounded memory growth.
const DefaultMaxKeys = 10_000

// perKeyRateLimiter is the shared rate-limit implementation. maxKeys caps
// concurrent buckets. At the cap the least recently used bucket is evicted.
func perKeyRateLimiter(rate float64, burst int, maxKeys int, keyFn func(*http.Request) string) func(http.Handler) http.Handler {
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}
	var (
		mu      sync.Mutex
		buckets = newBucketLRU(maxKeys)
	)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyFn(r)
			mu.Lock()
			b, ok := buckets.get(key)
			if !ok {
				b = &tokenBucket{tokens: float64(burst), lastFill: time.Now(), lastSeen: time.Now()}
				buckets.add(key, b)
			}
			mu.Unlock()

			if writeRateLimit(w, b.allow(rate, burst)) {
				next.ServeHTTP(w, r)
			}
		})
	}
}
