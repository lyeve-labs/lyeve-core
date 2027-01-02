package tracing

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-chi/chi/v5"

	"github.com/lyeve-labs/lyeve-core/internal/logstream"
)

// HTTPMiddleware returns a chi-compatible middleware providing W3C trace
// context propagation and per-request tracing. On each request it:
//
//  1. Extracts incoming trace context (traceparent, tracestate) from request headers
//  2. Creates a SERVER span named "{METHOD} {route}"
//  3. Records standard HTTP semantic conventions + user agent on the span
//  4. Injects the span context into response headers for downstream propagation
//  5. Records the HTTP status code and sets span error status on 4xx/5xx
//  6. Enriches the span with tenant_id (from context) and http.route (from chi)
//
// When the global TracerProvider is the SDK noop default (tracing disabled),
// the middleware is a transparent pass-through with near-zero overhead.
func HTTPMiddleware(serviceName string) func(http.Handler) http.Handler {
	propagator := otel.GetTextMapPropagator()
	tracer := otel.Tracer(serviceName, trace.WithInstrumentationVersion("v1"))

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := boundTraceState(propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header)))

			// The span is renamed by its route once routing is done. A name
			// built from the path would make one span name per identifier and
			// keep the identifier in it.
			method, methodName := spanMethod(r.Method)
			ctx, span := tracer.Start(ctx, methodName,
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.request.method", method),
					// A copy cut to a bound: the path as parsed shares memory
					// with the whole request line, and the exporter keeps the
					// span until it is sent. The full URL is not recorded,
					// because on a server request it is the path plus the
					// query string, which can carry a token.
					attribute.String("url.path", logstream.Clip(r.URL.Path, maxSpanURLBytes)),
					attribute.String("url.scheme", schemeFromReq(r)),
					// An absolute target gives the request its host as part of
					// the request line, and a user agent can fill the header
					// limit.
					attribute.String("server.address", logstream.Clip(r.Host, logstream.MaxValueBytes)),
					attribute.String("user_agent.original", logstream.Clip(r.UserAgent(), logstream.MaxValueBytes)),
				),
			)
			defer span.End()

			propagator.Inject(ctx, propagation.HeaderCarrier(w.Header()))

			ww := &tracingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			r = r.WithContext(ctx)

			// Enriched in a deferred call, because a handler that cuts its
			// response panics with http.ErrAbortHandler and never returns here.
			returned := false
			defer func() {
				attrs := []attribute.KeyValue{
					attribute.Int("http.response.status_code", ww.statusCode),
				}
				// Tenant ID: use raw context key to avoid importing core
				// (which creates an import cycle through config -> db -> tracing).
				if tenantID := tenantIDFromCtx(r.Context()); tenantID != "" {
					attrs = append(attrs, attribute.String("tenant.id", tenantID))
				}
				// HTTP route pattern: set by chi after handler matching.
				if rctx := chi.RouteContext(r.Context()); rctx != nil {
					if route := rctx.RoutePattern(); route != "" {
						attrs = append(attrs, attribute.String("http.route", route))
						span.SetName(methodName + " " + route)
					}
				}
				span.SetAttributes(attrs...)
				if ww.statusCode >= 400 {
					span.SetStatus(codes.Error, http.StatusText(ww.statusCode))
				}
				if !returned {
					span.SetStatus(codes.Error, "response cut")
				}

				slog.Debug("http span",
					"method", r.Method,
					"path", r.URL.Path,
					"status", ww.statusCode,
					"trace_id", span.SpanContext().TraceID().String(),
					"span_id", span.SpanContext().SpanID().String(),
				)
			}()

			next.ServeHTTP(ww, r)
			returned = true
		})
	}
}

// maxSpanURLBytes caps the path a span records, the bound the access log
// uses.
const maxSpanURLBytes = 256

// maxTraceStateBytes caps the tracestate a span carries on from the caller.
// W3C Trace Context asks a service to pass on at least 512 characters.
const maxTraceStateBytes = 1 << 10

// boundTraceState replaces the tracestate read from the request with a copy
// that shares no memory with the header, or with none when it is over the cap.
// The parser skips empty members and keeps the others as parts of the header,
// so a span would hold the whole header until it is exported.
func boundTraceState(ctx context.Context) context.Context {
	sc := trace.SpanContextFromContext(ctx)
	if sc.TraceState().Len() == 0 {
		return ctx
	}
	var own trace.TraceState
	if s := sc.TraceState().String(); len(s) <= maxTraceStateBytes {
		// What the parser wrote it also reads, so an error leaves none.
		own, _ = trace.ParseTraceState(s)
	}
	return trace.ContextWithRemoteSpanContext(ctx, sc.WithTraceState(own))
}

// standardMethods maps each of the nine standard methods to its net/http
// constant. The method as parsed shares memory with the request line, and the
// constant does not.
var standardMethods = map[string]string{
	http.MethodGet: http.MethodGet, http.MethodHead: http.MethodHead, http.MethodPost: http.MethodPost,
	http.MethodPut: http.MethodPut, http.MethodPatch: http.MethodPatch, http.MethodDelete: http.MethodDelete,
	http.MethodConnect: http.MethodConnect, http.MethodOptions: http.MethodOptions, http.MethodTrace: http.MethodTrace,
}

// spanMethod returns the method a span records and the one its name starts
// with. A client may send any token as a method, so one outside the standard
// nine is recorded as _OTHER and named HTTP, as the HTTP semantic conventions
// ask.
func spanMethod(m string) (method, name string) {
	if c, ok := standardMethods[m]; ok {
		return c, c
	}
	return "_OTHER", "HTTP"
}

// tracingResponseWriter captures the HTTP status code for span recording.
type tracingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *tracingResponseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Unwrap returns the underlying ResponseWriter for http.ResponseController access.
func (rw *tracingResponseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// Flush propagates to the underlying writer. This middleware wraps every request
// on both routers, so without a Flush the flush chain dies here and every
// streaming response (SSE) buffers until the connection closes.
func (rw *tracingResponseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// schemeFromReq returns "https" when the request uses TLS or has an
// X-Forwarded-Proto: https header. Otherwise "http".
func schemeFromReq(r *http.Request) string {
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		return "https"
	}
	return "http"
}

// Hijack passes a connection upgrade through to the writer underneath.
// Without it a WebSocket or SSE handler mounted below this middleware cannot
// take the socket, and the handshake fails with the response already committed.
func (rw *tracingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := rw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}
