package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"

	"github.com/lyeve-labs/lyeve-core/internal/logstream"
)

// A trace backend groups spans by name, and an exporter queues every span it
// has not sent yet. A span named by its path makes one group per identifier
// and carries the identifier, and a span attribute taken from the request as
// parsed keeps the whole request line, query string included.
func TestHTTPMiddleware_SpanNamesTheRouteAndClipsTheURL(t *testing.T) {
	exp, tp := testTraceProvider()
	defer tp.Shutdown(context.Background())
	defer resetTracing()

	r := chi.NewRouter()
	r.Use(HTTPMiddleware("test-service"))
	r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	long := "/items/" + strings.Repeat("a", 4096)
	for _, tc := range []struct {
		name, method, target string
		wantName, wantMethod string
		wantPath             string
	}{
		{"routed", http.MethodGet, "/items/42?token=secret", "GET /items/{id}", "GET", "/items/42"},
		{"unrouted", http.MethodGet, "/no/such/route?token=secret", "GET", "GET", "/no/such/route"},
		{"nonstandard method", "FOOBAR", "/no/such/route", "HTTP", "_OTHER", "/no/such/route"},
		{"long path", http.MethodGet, long, "GET /items/{id}", "GET", long[:maxSpanURLBytes]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp.Reset()
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.target, nil))

			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.wantName, spans[0].Name)
			attrs := spanAttrs(spans[0])
			assert.Equal(t, tc.wantMethod, attrs["http.request.method"])
			assert.Equal(t, tc.wantPath, attrs["url.path"])
			for k, v := range attrs {
				assert.NotContains(t, v, "token=secret", "attribute %q carries the query string", k)
			}
		})
	}
}

// The host and the user agent are the client's as well, and nothing in front of
// the span bounds either one short of the header limit.
func TestHTTPMiddleware_SpanClipsTheHostAndTheUserAgent(t *testing.T) {
	exp, tp := testTraceProvider()
	defer tp.Shutdown(context.Background())
	defer resetTracing()

	h := HTTPMiddleware("test-service")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	long := strings.Repeat("a", logstream.MaxValueBytes+1)
	for _, tc := range []struct {
		name, host, agent   string
		wantHost, wantAgent string
	}{
		{"short values stay whole", "api.example.com:8443", "TestAgent/1.0", "api.example.com:8443", "TestAgent/1.0"},
		{"long values are cut", long, long, long[:logstream.MaxValueBytes], long[:logstream.MaxValueBytes]},
		{"absent values stay empty", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp.Reset()
			req := httptest.NewRequest(http.MethodGet, "/items/42", nil)
			req.Host = tc.host
			req.Header.Set("User-Agent", tc.agent)
			h.ServeHTTP(httptest.NewRecorder(), req)

			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			attrs := spanAttrs(spans[0])
			assert.Equal(t, tc.wantHost, attrs["server.address"])
			assert.Equal(t, tc.wantAgent, attrs["user_agent.original"])
		})
	}
}

func TestHTTPMiddleware_SpansDoNotKeepTheRequest(t *testing.T) {
	const (
		requests = 1000
		// The server refuses a request whose line and headers pass this.
		size = 64 << 10
	)
	heapInUse := func() uint64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapInuse
	}
	long := strings.Repeat("a", size)

	for _, tc := range []struct {
		name, target string
		agent        string
		state        string
	}{
		{"long query", "/items/42?q=" + long, "", ""},
		// An absolute target gives the request its host from the request line.
		{"long query on an absolute target", "http://example.com/items/42?q=" + long, "", ""},
		{"long user agent", "/items/42", long, ""},
		{"padded tracestate", "/items/42", "", "a=b" + strings.Repeat(",", size)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp, tp := testTraceProvider()
			defer tp.Shutdown(context.Background())
			defer resetTracing()

			r := chi.NewRouter()
			r.Use(HTTPMiddleware("test-service"))
			r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

			before := heapInUse()
			for range requests {
				req := httptest.NewRequest(http.MethodGet, tc.target, nil)
				// The server allocates each header it reads, so no two requests
				// share one.
				req.Header.Set("User-Agent", strings.Clone(tc.agent))
				if tc.state != "" {
					req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
					req.Header.Set("tracestate", strings.Clone(tc.state))
				}
				r.ServeHTTP(httptest.NewRecorder(), req)
			}
			after := heapInUse()
			require.Len(t, exp.GetSpans(), requests, "the exporter keeps every span")

			var grown uint64
			if after > before {
				grown = after - before
			}
			t.Logf("heap in use grew by %d bytes over %d requests of %d bytes", grown, requests, size)
			// Keeping what every request sent would be about 64 MiB.
			assert.LessOrEqual(t, grown, uint64(16<<20), "the spans keep the requests")
		})
	}
}

// A handler that cuts its response never returns, and its span still names the
// route and carries the status it sent. It counts as failed, because a cut
// response often has the status 200.
func TestHTTPMiddleware_SpanOfACutResponseNamesTheRoute(t *testing.T) {
	exp, tp := testTraceProvider()
	defer tp.Shutdown(context.Background())
	defer resetTracing()

	r := chi.NewRouter()
	r.Use(HTTPMiddleware("test-service"))
	r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic(http.ErrAbortHandler)
	})
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items/42", nil))
	})

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /items/{id}", spans[0].Name)
	attrs := spanAttrs(spans[0])
	assert.Equal(t, "/items/{id}", attrs["http.route"])
	assert.Equal(t, "200", attrs["http.response.status_code"])
	assert.Equal(t, codes.Error, spans[0].Status.Code)
}
