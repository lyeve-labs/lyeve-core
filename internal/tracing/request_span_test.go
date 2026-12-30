package tracing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

// A pool with no tracer used to hand the request's own span to each query,
// whose deferred End then closed it before its route and status were set.
func TestDBQuerySpan_NilTracerLeavesTheRequestSpanOpen(t *testing.T) {
	exp, tp := testTraceProvider()
	defer tp.Shutdown(context.Background())
	defer resetTracing()

	r := chi.NewRouter()
	r.Use(HTTPMiddleware("test-service"))
	r.Get("/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		ctx, span := DBQuerySpan(r.Context(), nil, "query", "SELECT 1")
		RecordError(span, errors.New("query failed"))
		span.End()
		assert.True(t, trace.SpanFromContext(ctx).IsRecording(), "the request span ended with the query")
		w.WriteHeader(http.StatusAccepted)
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items/42", nil))

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /items/{id}", spans[0].Name)
	attrs := spanAttrs(spans[0])
	assert.Equal(t, "/items/{id}", attrs["http.route"])
	assert.Equal(t, "202", attrs["http.response.status_code"])
	assert.Empty(t, spans[0].Status.Description, "the query's error is not the request's")
}
