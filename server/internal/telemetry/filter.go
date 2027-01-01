package telemetry

import (
	"strings"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// allowed are the attributes that may leave the computer on spans and on
// otelhttp's metrics, besides our own ("snoopy.", user and uid). otelhttp
// also sets the client's and the server's address, the user agent and the
// whole URL; those are left out, and so is whatever it adds in the future.
var allowed = map[attribute.Key]bool{
	"http.request.method":       true,
	"http.response.status_code": true,
	"http.route":                true,
	"http.request.body.size":    true,
	"http.response.body.size":   true,
	"url.scheme":                true,
	"network.protocol.name":     true,
	"network.protocol.version":  true,
	"error.type":                true,
	"exception.type":            true,
	"exception.message":         true, // scrubbed
	"user":                      true,
	"uid":                       true,
}

func keep(kv attribute.KeyValue) bool {
	return allowed[kv.Key] || strings.HasPrefix(string(kv.Key), "snoopy.")
}

func clean(in []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(in))
	for _, kv := range in {
		if !keep(kv) {
			continue
		}
		if kv.Value.Type() == attribute.STRING && kv.Key != "http.route" {
			kv.Value = attribute.StringValue(scrub(kv.Value.AsString()))
		}
		out = append(out, kv)
	}
	return out
}

// httpView limits the attributes of otelhttp's metrics.
func httpView() sdkmetric.View {
	return sdkmetric.NewView(sdkmetric.Instrument{Name: "http.*"}, sdkmetric.Stream{AttributeFilter: keep})
}

// filterSpans hands on spans with nothing but allowed attributes.
type filterSpans struct{ sdktrace.SpanProcessor }

func (f filterSpans) OnEnd(s sdktrace.ReadOnlySpan) { f.SpanProcessor.OnEnd(cleanSpan{s}) }

type cleanSpan struct{ sdktrace.ReadOnlySpan }

func (s cleanSpan) Attributes() []attribute.KeyValue { return clean(s.ReadOnlySpan.Attributes()) }

func (s cleanSpan) Status() sdktrace.Status {
	st := s.ReadOnlySpan.Status()
	st.Description = scrub(st.Description)
	return st
}

func (s cleanSpan) Events() []sdktrace.Event {
	in := s.ReadOnlySpan.Events()
	out := make([]sdktrace.Event, len(in))
	for i, e := range in {
		e.Attributes = clean(e.Attributes)
		out[i] = e
	}
	return out
}
