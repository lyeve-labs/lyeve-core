//go:build !mutest

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// signInProtection stands in for the rate-limit plugin's sign-in protection:
// mounted where the plugin chain mounts, it sets its headers on every request
// it lets through, whatever is there already.
func signInProtection(limit, remaining, policy string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/admin/auth/login" {
				h := w.Header()
				for _, p := range []string{"", "X-"} {
					h.Set(p+"RateLimit-Limit", limit)
					h.Set(p+"RateLimit-Remaining", remaining)
					h.Set(p+"RateLimit-Reset", "4102444800")
				}
				h.Set("RateLimit-Policy", policy)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// A wrong-password sign-in passes the plugin's sign-in protection and then the
// engine's public limiter, whose route limit is 10 and global cap 100. The
// headers describe whichever of the three is nearest to refusing.
func TestAdminSignIn_RateLimitHeadersDescribeTheNearestLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	pool := testdb.Postgres(t)
	seedUser(t, pool, "limits@example.com", "correct-password", []string{"admin"})

	for _, tc := range []struct {
		name       string
		protection func(http.Handler) http.Handler
		want       map[string]string
	}{
		{
			name:       "sign-in protection with 4 left keeps its set",
			protection: signInProtection("5", "4", "5;w=900"),
			want: map[string]string{
				"RateLimit-Limit": "5", "RateLimit-Remaining": "4", "RateLimit-Reset": "4102444800", "RateLimit-Policy": "5;w=900",
				"X-RateLimit-Limit": "5", "X-RateLimit-Remaining": "4", "X-RateLimit-Reset": "4102444800",
			},
		},
		{
			name:       "route limit with 9 left takes the set from a protection with 50",
			protection: signInProtection("60", "50", "60;w=900"),
			want: map[string]string{
				"RateLimit-Limit": "10", "RateLimit-Remaining": "9", "RateLimit-Policy": "10;w=2",
				"X-RateLimit-Limit": "10", "X-RateLimit-Remaining": "9",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, err := NewAdminRouter(pool, testConfig(), WithLifetime(testLifetime(t)), WithMiddleware(tc.protection))
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/api/admin/auth/login",
				strings.NewReader(makeLoginBody("limits@example.com", "wrong-password")))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "203.0.113.7:4000"
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			for name, want := range tc.want {
				assert.Equal(t, want, rec.Header().Get(name), name)
			}
			if tc.want["RateLimit-Reset"] == "" {
				assert.NotEqual(t, "4102444800", rec.Header().Get("RateLimit-Reset"), "Reset comes from the same limit as the rest")
				assert.Equal(t, rec.Header().Get("RateLimit-Reset"), rec.Header().Get("X-RateLimit-Reset"))
			}
		})
	}
}
