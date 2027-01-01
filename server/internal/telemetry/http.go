package telemetry

import (
	"context"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
)

// propagator carries the trace between components (W3C traceparent). Baggage
// is not passed on: anyone could put anything in it.
var propagator = propagation.TraceContext{}

// Coverage is how much of an HTTP request is recorded.
type Coverage int

// Coverages. Neither continuous streams nor the pictures of a live view may
// have a span each.
const (
	Full        Coverage = iota // a span and the HTTP metrics
	MetricsOnly                 // no span; the handler may start one (StartRequest)
	None                        // nothing: streams last for hours
)

func (t *Telemetry) httpOptions(tracers trace.TracerProvider) []otelhttp.Option {
	return []otelhttp.Option{otelhttp.WithMeterProvider(t.meters), otelhttp.WithTracerProvider(tracers), otelhttp.WithPropagators(propagator)}
}

// Handler records the requests that h answers and continues the callers'
// traces.
func (t *Telemetry) Handler(h http.Handler, coverage func(*http.Request) Coverage) http.Handler {
	if !t.enabled {
		return h
	}
	// The route is known once h has set r.Pattern, as http.ServeMux does.
	full := otelhttp.NewHandler(otelhttp.RouteMiddleware(h), "", append(t.httpOptions(t.tracers), otelhttp.WithRouteTracking())...)
	metrics := otelhttp.NewHandler(h, "", t.httpOptions(nooptrace.NewTracerProvider())...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch coverage(r) {
		case Full:
			full.ServeHTTP(w, r)
		case MetricsOnly:
			metrics.ServeHTTP(w, r)
		default:
			h.ServeHTTP(w, r)
		}
	})
}

// Traced reports whether the client of r sent a trace to continue.
func Traced(r *http.Request) bool {
	return trace.SpanContextFromContext(propagator.Extract(context.Background(), propagation.HeaderCarrier(r.Header))).IsValid()
}

// StartRequest starts the server span of a request for which Handler did not
// (MetricsOnly and None).
func (t *Telemetry) StartRequest(r *http.Request, route string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !t.enabled {
		return r.Context(), nooptrace.Span{}
	}
	ctx := propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	attrs = append(attrs, attribute.String("http.request.method", r.Method), attribute.String("http.route", route))
	return t.Tracer.Start(ctx, r.Method+" "+route, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
}

// StreamOpened records that a client opened a stream that may last for hours:
// a span that is over at once, with an event.
func (t *Telemetry) StreamOpened(r *http.Request, route string, attrs ...attribute.KeyValue) {
	_, span := t.StartRequest(r, route, attrs...)
	span.AddEvent("snoopy.stream.opened")
	span.End()
}

// Transport records the requests sent through base. Only a request that is
// part of a trace already gets a span: background work that repeats every few
// seconds (probes, the next picture) would otherwise start a trace each time.
// The ones for which stream returns true take part in the caller's trace
// without a span of their own, which would last as long as the response.
func (t *Telemetry) Transport(base http.RoundTripper, stream func(*http.Request) bool) http.RoundTripper {
	if !t.enabled {
		return base
	}
	return &transport{
		full:    otelhttp.NewTransport(base, t.httpOptions(t.tracers)...),
		metrics: otelhttp.NewTransport(base, t.httpOptions(nooptrace.NewTracerProvider())...),
		stream:  stream,
	}
}

type transport struct {
	full, metrics http.RoundTripper
	stream        func(*http.Request) bool
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !trace.SpanContextFromContext(r.Context()).IsValid() || t.stream != nil && t.stream(r) {
		return t.metrics.RoundTrip(r)
	}
	return t.full.RoundTrip(r)
}
