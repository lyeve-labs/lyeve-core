package tracing

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// spanCollector is an OTLP collector that counts the spans it is sent.
type spanCollector struct {
	collector.UnimplementedTraceServiceServer
	mu    sync.Mutex
	spans int
}

func (c *spanCollector) Export(_ context.Context, req *collector.ExportTraceServiceRequest) (*collector.ExportTraceServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			c.spans += len(ss.Spans)
		}
	}
	return &collector.ExportTraceServiceResponse{}, nil
}

// rawRequest sends a request exactly as written, because net/http's client
// refuses to send the bytes under test.
func rawRequest(t *testing.T, addr, head string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = fmt.Fprintf(conn, "%s\r\nConnection: close\r\n\r\n", head)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode, "the request must reach the handler")
}

// OTLP over gRPC refuses a string that is not valid UTF-8, and the exporter
// then drops every span of the batch, other callers' included.
func TestInit_InvalidTextDoesNotLoseTheBatch(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	got := &spanCollector{}
	srv := grpc.NewServer()
	collector.RegisterTraceServiceServer(srv, got)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	shutdown, err := Init(context.Background(), Config{Endpoint: lis.Addr().String(), Insecure: true, SamplingRate: 1})
	require.NoError(t, err)
	t.Cleanup(resetTracing)

	db := NewDBTracer("test-service")
	app := httptest.NewServer(HTTPMiddleware("test-service")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, query := db.Span(r.Context(), "query", "SELECT '\xff'")
		RecordError(query, errors.New("duplicate entry '\xff'"))
		query.End()
		// A plugin names its span's route by the path it was sent.
		_, own := PluginSpan(r.Context(), "probe", "Start", r.Method+" "+r.URL.Path)
		own.SetAttributes(attribute.StringSlice("probe.values", []string{"plain", r.UserAgent()}))
		own.RecordError(errors.New(r.URL.Path))
		own.End()
		w.WriteHeader(http.StatusOK)
	})))
	t.Cleanup(app.Close)
	addr := app.Listener.Addr().String()

	heads := []string{
		"GET /%ff HTTP/1.1\r\nHost: example.com",
		"GET http://a%ff/ HTTP/1.1\r\nHost: example.com",
		"GET / HTTP/1.1\r\nHost: example.com\r\nUser-Agent: ua\xff",
		"GET /plain HTTP/1.1\r\nHost: example.com\r\nUser-Agent: plain",
	}
	for _, h := range heads {
		rawRequest(t, addr, h)
	}
	app.Close()
	require.NoError(t, shutdown(context.Background()), "the last batch must be accepted")

	got.mu.Lock()
	defer got.mu.Unlock()
	assert.Equal(t, 3*len(heads), got.spans, "each request sends its own span, a database span and a plugin's")
}

// Marshaling is what refuses a string that is not valid, so a span that
// marshals holds none in any field that can carry one.
func TestValidSpan_LeavesNoFieldThatCannotBeSent(t *testing.T) {
	const bad = "a\xffb"
	str := func(s string) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
	}
	attrs := func() []*commonpb.KeyValue {
		return []*commonpb.KeyValue{
			{Key: bad, Value: str(bad)},
			{Key: "list", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{str(bad)}}}}},
			{Key: "map", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: []*commonpb.KeyValue{{Key: "k", Value: str(bad)}}}}}},
			{Key: "none"},
		}
	}
	span := &tracepb.Span{
		Name: bad, Attributes: attrs(), Status: &tracepb.Status{Message: bad},
		Events: []*tracepb.Span_Event{{Name: bad, Attributes: attrs()}},
		Links:  []*tracepb.Span_Link{{Attributes: attrs()}},
	}
	_, err := proto.Marshal(span)
	require.Error(t, err, "the span as built must be one a collector refuses")

	validSpan(span)
	_, err = proto.Marshal(span)
	require.NoError(t, err)
	assert.Equal(t, validText(bad), span.Name)
	assert.Len(t, []rune(span.Name), 3, "one mark for the bad byte")

	plain := &tracepb.Span{Name: "GET /items/{id}"}
	validSpan(plain)
	assert.Equal(t, "GET /items/{id}", plain.Name)
}
