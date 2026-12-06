package middleware

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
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
		v.retryAt = now.Add(refillDelay((1 - b.tokens) / rate))
	}
	v.limit = httpx.RateLimit{
		Limit:     burst,
		Remaining: max(int(math.Floor(b.tokens)), 0),
		ResetAt:   now.Add(refillDelay((float64(burst) - b.tokens) / rate)),
		Window:    secondsToDuration(float64(burst) / rate),
	}
	return v
}

// maxRefillDelay bounds how far ahead a bucket names its refill. A rate the
// config accepts, such as 1e-11 a second, puts the refill past what a
// Duration holds, and the conversion wraps negative: Reset then lands in the
// past and Retry-After reads 1, so a client retries at once instead of
// backing off.
const maxRefillDelay = 365 * 24 * time.Hour

// refillDelay converts seconds until a refill into a Duration that is never
// negative, never wraps and never lies beyond maxRefillDelay.
func refillDelay(seconds float64) time.Duration {
	return min(secondsToDuration(seconds), maxRefillDelay)
}

// secondsToDuration converts seconds into a Duration that is never negative
// and never wraps. Past math.MaxInt32 seconds, which no rate-limit header
// names, it saturates at the largest Duration. The Policy window is the raw
// quotient through here, so a bucket slower than a year still names its own
// window, and one too slow for any header names none.
func secondsToDuration(seconds float64) time.Duration {
	if math.IsNaN(seconds) || seconds <= 0 {
		return 0
	}
	if seconds > math.MaxInt32 {
		return math.MaxInt64
	}
	return time.Duration(seconds * float64(time.Second))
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

// probePaths are the health probes, which the per-address limiter never
// refuses: a load balancer or an orchestrator asks from one address far more
// often than any limit an operator sets for clients. Matched exactly, so a
// path that only starts with a probe's name is limited.
var probePaths = map[string]bool{"/healthz": true, "/readyz": true, "/startup": true}

// isProbe reports whether r asks a health probe. The router matches the
// escaped path, so a request whose path carries an escape, such as
// /health%7a, routes elsewhere and is limited. A probe answers GET and HEAD,
// so any other method is limited too.
func isProbe(r *http.Request) bool {
	return r.URL.RawPath == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) && probePaths[r.URL.Path]
}

// clientIP is the address the request is counted against, without its port.
// ClientAddress has already put the client's address there when the request
// came through a trusted proxy.
func clientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// RateLimiter returns the per-address token-bucket limiter every request
// passes first, the health probes excepted. rate is sustained requests a
// second and burst the bucket size. A refused request is answered 429 with
// Retry-After and the rate-limit headers. An allowed one carries the token it
// took on its context, which TenantRateLimit gives back when the request's
// tenant has a limit of its own and that limit admits it. A call the engine
// made to itself counts in the bucket LoopbackCaller named for it, and keeps
// that charge.
func RateLimiter(rate float64, burst int) func(http.Handler) http.Handler {
	buckets := newBucketStore(0)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isProbe(r) {
				next.ServeHTTP(w, r)
				return
			}
			loopback := loopbackBucketFromCtx(r)
			key := loopback
			if key == "" {
				key = bucketAddress(clientIP(r))
			}
			b := buckets.get(key, burst)
			if !writeRateLimit(w, b.allow(rate, burst)) {
				return
			}
			if loopback == "" {
				r = r.WithContext(context.WithValue(r.Context(), reservationKey{}, &reservation{bucket: b, burst: burst}))
			}
			next.ServeHTTP(w, r)
		})
	}
}

type reservationKey struct{}

// reservation is the token a request took from its address's bucket in
// RateLimiter, held until the request's tenant is known.
type reservation struct {
	bucket   *tokenBucket
	burst    int
	returned atomic.Bool
}

// giveBack returns the token to its bucket, once however often it is called.
func (rv *reservation) giveBack() {
	if rv.returned.CompareAndSwap(false, true) {
		rv.bucket.giveBack(rv.burst)
	}
}

// giveBack returns one token, never filling the bucket past burst.
func (b *tokenBucket) giveBack(burst int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = math.Min(float64(burst), b.tokens+1)
}

// TenantLimitSource answers a tenant's own rate limit and hears each
// refusal it causes. The engine host implements it from the resolver a
// plugin registered.
type TenantLimitSource interface {
	TenantRateLimit(tenantID, address string) (core.RouteRateLimit, bool)
	TenantRateLimitRefused(core.TenantRateLimitRefusal)
}

// TenantRateLimit charges a request whose tenant is known to that tenant's
// own limit, kept per tenant and address. When that limit admits the
// request, the token RateLimiter took from the address's bucket goes back.
// A request the tenant's limit refuses keeps that token, so one credential
// cannot keep a caller authenticating once its address's allowance is
// spent. A request whose tenant has no limit keeps the charge RateLimiter
// made.
// It is mounted directly after TenantHeader, the first point a request's
// tenant is proven.
//
// A tenant's limit is never above the global one: a rate or burst larger
// than globalRate or globalBurst is lowered to it. With no global limit
// (globalRate 0) a tenant's limit applies as stored. A call the engine made
// to itself keeps the bucket LoopbackCaller named for it.
func TenantRateLimit(src TenantLimitSource, globalRate float64, globalBurst int) func(http.Handler) http.Handler {
	if src == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	buckets := newBucketStore(0)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenant := TenantIDFromCtx(r)
			if tenant == "" || loopbackBucketFromCtx(r) != "" {
				next.ServeHTTP(w, r)
				return
			}
			ip := clientIP(r)
			l, ok := src.TenantRateLimit(tenant, ip)
			if !ok || !(l.Rate > 0) || l.Burst <= 0 {
				next.ServeHTTP(w, r)
				return
			}
			if globalRate > 0 {
				l.Rate = math.Min(l.Rate, globalRate)
				l.Burst = min(l.Burst, globalBurst)
			}
			v := buckets.get(tenant+":"+bucketAddress(ip), l.Burst).allow(l.Rate, l.Burst)
			if v.allowed {
				if rv, ok := r.Context().Value(reservationKey{}).(*reservation); ok {
					rv.giveBack()
				}
				httpx.SetRateLimitHeaders(w.Header(), v.limit)
				next.ServeHTTP(w, r)
				return
			}
			src.TenantRateLimitRefused(core.TenantRateLimitRefusal{
				TenantID: tenant, Address: ip, Method: r.Method, Path: r.URL.Path, Limit: l, At: time.Now(),
			})
			writeRateLimit(w, v)
		})
	}
}

// DefaultMaxKeys is the default maximum number of rate-limit buckets in the
// bucket store. Once reached, the least-recently-used bucket is
// evicted on each new-key insert, preventing unbounded memory growth.
const DefaultMaxKeys = 10_000

// bucketStore holds one token bucket per key, at most maxKeys of them. At
// the cap the least recently used bucket is evicted.
type bucketStore struct {
	mu  sync.Mutex
	lru *bucketLRU
}

func newBucketStore(maxKeys int) *bucketStore {
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}
	return &bucketStore{lru: newBucketLRU(maxKeys)}
}

// get returns key's bucket, created full when it is new.
func (s *bucketStore) get(key string, burst int) *tokenBucket {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.lru.get(key)
	if !ok {
		now := time.Now()
		b = &tokenBucket{tokens: float64(burst), lastFill: now, lastSeen: now}
		s.lru.add(key, b)
	}
	return b
}
