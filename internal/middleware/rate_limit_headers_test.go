package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rateLimitHeaderNames are the seven headers a limiter writes as one set.
var rateLimitHeaderNames = []string{
	"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset", "RateLimit-Policy",
	"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset",
}

// engineWriters are the engine's two limiters that write rate-limit headers,
// each built over one bucket of rate and burst.
var engineWriters = []struct {
	name string
	wrap func(rate float64, burst int, next http.Handler) http.Handler
}{
	{"public limiter", func(rate float64, burst int, next http.Handler) http.Handler {
		l := NewPublicEndpointRateLimiter(map[string]PublicRateLimitConfig{"POST:/sign-in": {Rate: rate, Burst: burst}}, nil, nil)
		return l.Wrap(http.MethodPost, "/sign-in", next)
	}},
	{"per-address limiter", func(rate float64, burst int, next http.Handler) http.Handler {
		return RateLimiter(rate, burst)(next)
	}},
}

// earlierLimiter stands in for a limiter that runs ahead of the engine's and
// sets its headers whatever is already there, the way the rate-limit plugin
// does.
func earlierLimiter(set map[string]string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range set {
			w.Header().Set(k, v)
		}
		next.ServeHTTP(w, r)
	})
}

// limitSet is a full set of rate-limit headers with the given values.
func limitSet(limit, remaining int, reset int64, policy string) map[string]string {
	l, rem, rs := strconv.Itoa(limit), strconv.Itoa(remaining), strconv.FormatInt(reset, 10)
	return map[string]string{
		"RateLimit-Limit": l, "RateLimit-Remaining": rem, "RateLimit-Reset": rs, "RateLimit-Policy": policy,
		"X-RateLimit-Limit": l, "X-RateLimit-Remaining": rem, "X-RateLimit-Reset": rs,
	}
}

func signIn(h http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/sign-in", nil)
	req.RemoteAddr = "203.0.113.7:4000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertHeaderSet(t *testing.T, rec *httptest.ResponseRecorder, want map[string]string) {
	t.Helper()
	for _, name := range rateLimitHeaderNames {
		assert.Equal(t, want[name], rec.Header().Get(name), name)
	}
}

func resetHeader(t *testing.T, rec *httptest.ResponseRecorder) time.Time {
	t.Helper()
	reset, err := strconv.ParseInt(rec.Header().Get("RateLimit-Reset"), 10, 64)
	require.NoError(t, err, "RateLimit-Reset is a Unix timestamp")
	assert.Equal(t, rec.Header().Get("RateLimit-Reset"), rec.Header().Get("X-RateLimit-Reset"))
	return time.Unix(reset, 0)
}

// The sign-in protection with four attempts left is nearer to refusing than
// an engine limit with ninety-nine, so its set stays on the response whole.
func TestRateLimitHeaders_StricterEarlierWriterKeepsItsSet(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			protection := limitSet(5, 4, 4102444800, "5;w=900")
			rec := signIn(earlierLimiter(protection, wr.wrap(50, 100, http.HandlerFunc(okHandler))))
			require.Equal(t, http.StatusOK, rec.Code)
			assertHeaderSet(t, rec, protection)
		})
	}
}

// An engine limit with two requests left is nearer to refusing than an
// earlier limit with sixty, so it replaces every header of the earlier set.
func TestRateLimitHeaders_StricterLaterWriterTakesTheWholeSet(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			before := time.Now()
			rec := signIn(earlierLimiter(limitSet(100, 60, 4102444800, "100;w=2"), wr.wrap(1, 3, http.HandlerFunc(okHandler))))
			require.Equal(t, http.StatusOK, rec.Code)
			reset := resetHeader(t, rec)
			assert.False(t, reset.Before(before.Add(time.Second)), "Reset names when the spent request is back")
			assert.True(t, reset.Before(before.Add(3*time.Second)), "Reset is the engine's, not the earlier limit's")
			assertHeaderSet(t, rec, limitSet(3, 2, reset.Unix(), "3;w=3"))
		})
	}
}

// Two limits with the same count left: an earlier set whose allowance is back
// later than the engine's keeps the headers whole.
func TestRateLimitHeaders_TieKeepsAnEarlierSetThatResetsLater(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			earlier := limitSet(9, 4, 4102444800, "9;w=30")
			rec := signIn(earlierLimiter(earlier, wr.wrap(1, 5, http.HandlerFunc(okHandler))))
			require.Equal(t, http.StatusOK, rec.Code)
			assertHeaderSet(t, rec, earlier)
		})
	}
}

// The engine's limit and a later limit with a longer window both have two
// requests left. The engine's allowance is back in 3 s and the later one's in
// 60 s, so the later set takes the headers, and Reset names when both limits
// are full again.
func TestRateLimitHeaders_TieWithALongerWindowTakesTheSet(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			before := time.Now()
			stricterWindow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpx.OfferRateLimitHeaders(w.Header(), httpx.RateLimit{
					Limit: 3, Remaining: 2, ResetAt: before.Add(time.Minute), Window: time.Minute,
				})
				okHandler(w, r)
			})
			rec := signIn(wr.wrap(1, 3, stricterWindow))
			require.Equal(t, http.StatusOK, rec.Code)
			reset := resetHeader(t, rec)
			assert.False(t, reset.Before(before.Add(time.Minute)), "Reset is the longer window's")
			assertHeaderSet(t, rec, limitSet(3, 2, reset.Unix(), "3;w=60"))
		})
	}
}

// A refusal writes the refusing limit's own set, however much the earlier
// limit had left, with a Retry-After rounded up to when one request is back
// and a Reset naming when the whole allowance is.
func TestRateLimitHeaders_RefusalWritesItsOwnSet(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			h := earlierLimiter(limitSet(60, 50, 4102444800, "60;w=1"), wr.wrap(2.0/60, 2, http.HandlerFunc(okHandler)))
			before := time.Now()
			signIn(h)
			signIn(h)
			rec := signIn(h)
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
			assert.Equal(t, "30", rec.Header().Get("Retry-After"), "one request is back in 30 s, rounded up")
			reset := resetHeader(t, rec)
			assert.False(t, reset.Before(before.Add(60*time.Second)), "Reset names when both requests are back")
			assertHeaderSet(t, rec, limitSet(2, 0, reset.Unix(), "2;w=60"))
			assert.JSONEq(t, `{"error":"rate limit exceeded","remaining":0,"limit":2}`, rec.Body.String())
		})
	}
}

// Remaining counts the request being answered, so the first of five reads 4.
func TestEngineRateLimiters_ReportRemainingAfterTheRequest(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			rec := signIn(wr.wrap(5.0/900, 5, http.HandlerFunc(okHandler)))
			assert.Equal(t, "4", rec.Header().Get("RateLimit-Remaining"))
			assert.Equal(t, "4", rec.Header().Get("X-RateLimit-Remaining"))
		})
	}
}

// Reset rounds up. Truncated, it names a second already under way, and a
// client that waits until then finds the allowance still short.
func TestEngineRateLimiters_RoundResetUp(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			before := time.Now()
			rec := signIn(wr.wrap(5.0/900, 5, http.HandlerFunc(okHandler)))
			assert.False(t, resetHeader(t, rec).Before(before.Add(180*time.Second)),
				"one of five back at 5 per 900 s takes 180 s")
		})
	}
}

// The policy names the seconds the burst takes to refill, not one second for
// every bucket.
func TestEngineRateLimiters_NameTheWindowTheBurstSpans(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			for _, tc := range []struct {
				rate  float64
				burst int
				want  string
			}{
				{5.0 / 900, 5, "5;w=900"},
				{50, 100, "100;w=2"},
				{10, 5, "5;w=1"},
				{11.0 / 604800, 143, "143;w=7862400"},
				{1.0 / 63072000, 1, "1;w=63072000"},
				{0, 3, ""},
			} {
				rec := signIn(wr.wrap(tc.rate, tc.burst, http.HandlerFunc(okHandler)))
				assert.Equal(t, tc.want, rec.Header().Get("RateLimit-Policy"))
			}
		})
	}
}

// Within the public limiter a route's own limit and the global cap both
// count a request, and the one nearer to refusing writes the headers.
func TestPublicEndpointRateLimiter_RouteLimitOutranksALooserGlobalCap(t *testing.T) {
	l := NewPublicEndpointRateLimiter(
		map[string]PublicRateLimitConfig{"POST:/sign-in": {Rate: 5, Burst: 10}},
		&PublicRateLimitConfig{Rate: 50, Burst: 100}, nil)
	rec := signIn(l.Wrap(http.MethodPost, "/sign-in", http.HandlerFunc(okHandler)))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "10", rec.Header().Get("RateLimit-Limit"))
	assert.Equal(t, "9", rec.Header().Get("RateLimit-Remaining"))
	assert.Equal(t, "10;w=2", rec.Header().Get("RateLimit-Policy"))
}

// A rate so small that its refill outgrows a Duration still names a refill
// ahead and a long wait. Unbounded, the conversion wrapped negative: Reset
// landed in the past and Retry-After read 1, so a client retried at once.
func TestEngineRateLimiters_BoundATinyRatesRefill(t *testing.T) {
	for _, wr := range engineWriters {
		t.Run(wr.name, func(t *testing.T) {
			h := wr.wrap(1e-11, 1, http.HandlerFunc(okHandler))
			before := time.Now()
			first := signIn(h)
			require.Equal(t, http.StatusOK, first.Code)
			assert.True(t, resetHeader(t, first).After(before.Add(300*24*time.Hour)), "Reset lies about a year ahead")
			assert.Empty(t, first.Header().Values("RateLimit-Policy"), "a window past any header names none")

			refused := signIn(h)
			require.Equal(t, http.StatusTooManyRequests, refused.Code)
			assert.True(t, resetHeader(t, refused).After(before.Add(300*24*time.Hour)), "Reset lies about a year ahead")
			retry, err := strconv.Atoi(refused.Header().Get("Retry-After"))
			require.NoError(t, err)
			assert.Greater(t, retry, 300*24*3600, "Retry-After asks for a long wait")
		})
	}
}
