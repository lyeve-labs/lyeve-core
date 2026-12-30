package tracing

import (
	"context"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// validTextClient makes every string of a batch valid UTF-8 before it is sent.
// OTLP over gRPC refuses a string that is not, and the whole batch with it, so
// one request holding a stray byte would lose the spans of every other caller.
// It sits where all spans leave, so a plugin's own spans pass it too.
type validTextClient struct{ otlptrace.Client }

func (c validTextClient) UploadTraces(ctx context.Context, batch []*tracepb.ResourceSpans) error {
	for _, rs := range batch {
		validAttributes(rs.GetResource().GetAttributes())
		for _, ss := range rs.GetScopeSpans() {
			validAttributes(ss.GetScope().GetAttributes())
			for _, s := range ss.GetSpans() {
				validSpan(s)
			}
		}
	}
	return c.Client.UploadTraces(ctx, batch)
}

func validSpan(s *tracepb.Span) {
	s.Name = validText(s.Name)
	validAttributes(s.Attributes)
	if s.Status != nil {
		s.Status.Message = validText(s.Status.Message)
	}
	for _, e := range s.Events {
		e.Name = validText(e.Name)
		validAttributes(e.Attributes)
	}
	for _, l := range s.Links {
		validAttributes(l.Attributes)
	}
}

func validAttributes(attrs []*commonpb.KeyValue) {
	for _, kv := range attrs {
		kv.Key = validText(kv.Key)
		validValue(kv.Value)
	}
}

func validValue(v *commonpb.AnyValue) {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		x.StringValue = validText(x.StringValue)
	case *commonpb.AnyValue_ArrayValue:
		for _, e := range x.ArrayValue.GetValues() {
			validValue(e)
		}
	case *commonpb.AnyValue_KvlistValue:
		validAttributes(x.KvlistValue.GetValues())
	}
}

// validText replaces each run of bytes that is not valid UTF-8 with U+FFFD.
func validText(s string) string {
	return strings.ToValidUTF8(s, string(utf8.RuneError))
}
