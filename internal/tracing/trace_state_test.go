package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func TestHTTPMiddleware_TraceStateIsPassedOnWithinItsCap(t *testing.T) {
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	big := "a=" + strings.Repeat("x", 250)
	for _, tc := range []struct{ name, header, want string }{
		{"valid", "rojo=00f067aa0ba902b7,congo=t61rcWkgMzE", "rojo=00f067aa0ba902b7,congo=t61rcWkgMzE"},
		{"padded with empty members", "a=b" + strings.Repeat(",", 4096), "a=b"},
		{"at the 512 characters W3C asks for", big + ",b" + big[1:], big + ",b" + big[1:]},
		{"over the cap", strings.Join([]string{big, "b" + big[1:], "c" + big[1:], "d" + big[1:], "e" + big[1:]}, ","), ""},
		{"none", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp, tp := testTraceProvider()
			defer tp.Shutdown(context.Background())
			defer resetTracing()

			next := http.Header{}
			h := HTTPMiddleware("test-service")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				otel.GetTextMapPropagator().Inject(r.Context(), propagation.HeaderCarrier(next))
			}))
			req := httptest.NewRequest(http.MethodGet, "/items/42", nil)
			req.Header.Set("traceparent", parent)
			req.Header.Set("tracestate", tc.header)
			h.ServeHTTP(httptest.NewRecorder(), req)

			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", spans[0].SpanContext.TraceID().String(), "the caller's trace goes on")
			assert.True(t, spans[0].Parent.IsRemote())
			assert.Equal(t, tc.want, spans[0].SpanContext.TraceState().String(), "on the span")
			assert.Equal(t, tc.want, next.Get("tracestate"), "to the next service")
		})
	}
}
