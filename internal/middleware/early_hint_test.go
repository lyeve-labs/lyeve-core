package middleware_test

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/middleware"
)

// An early hint precedes the response. A middleware that took it for the
// response dropped the status that followed, and the client read a 200 where
// the handler answered 500. It runs against a real server, because a recorder
// takes the hint for the response itself.
func TestEarlyHint_LeavesTheStatusThatFollows(t *testing.T) {
	keyLog, sink := &auditCapture{}, &testSink{}
	asKey := func(next http.Handler) http.Handler {
		logged := middleware.APIKeyAudit(keyLog.logFn(), nil)(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logged.ServeHTTP(w, withAPIKeyClaims(r, "key-1"))
		})
	}
	for name, mw := range map[string]func(http.Handler) http.Handler{
		"compression":       middleware.CompressWithLevelFunc(nil),
		"the cache headers": middleware.CacheWithPolicy(middleware.CachePolicy{Public: true}),
		"request capture":   middleware.RequestCapture(sink),
		"the API key log":   asKey,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Link", "</app.css>; rel=preload")
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusInternalServerError)
			})))
			defer srv.Close()

			var hints []int
			req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
			require.NoError(t, err)
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("If-None-Match", `"stale"`)
			req = req.WithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				Got1xxResponse: func(code int, _ textproto.MIMEHeader) error { hints = append(hints, code); return nil },
			}))
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, []int{http.StatusEarlyHints}, hints, "the hint reaches the client")
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		})
	}
	require.Equal(t, 1, sink.Count())
	assert.Equal(t, http.StatusInternalServerError, sink.Last().StatusCode)
	require.Len(t, keyLog.records(), 1)
	assert.Equal(t, http.StatusInternalServerError, keyLog.records()[0].status)
}

// The response after a hint is compressed and tagged as it is without one.
func TestEarlyHint_LeavesTheBodyThatFollows(t *testing.T) {
	want := strings.Repeat("hello world ", 200)
	srv := httptest.NewServer(middleware.CompressWithLevelFunc(nil)(middleware.CacheWithPolicy(middleware.CachePolicy{Public: true})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusEarlyHints)
			_, _ = io.WriteString(w, want)
		}))))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
	assert.NotEmpty(t, resp.Header.Get("ETag"))
	zr, err := gzip.NewReader(resp.Body)
	require.NoError(t, err)
	got, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}
