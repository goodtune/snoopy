// Package telemetrytest records a component's telemetry in memory.
package telemetrytest

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"snoopy/internal/telemetry"
)

// Recorder holds what was emitted, as a collector would get it.
type Recorder struct {
	*telemetry.Telemetry
	t      testing.TB
	reader *sdkmetric.ManualReader
	spans  *tracetest.SpanRecorder
	logs   *logRecorder
}

// New returns telemetry for component that is recorded until the test ends.
// The local log goes to the test's.
func New(t testing.TB, component string) *Recorder {
	t.Helper()
	r := &Recorder{t: t, reader: sdkmetric.NewManualReader(), spans: tracetest.NewSpanRecorder(), logs: &logRecorder{}}
	var (
		mu   sync.Mutex
		over bool
		stop func(context.Context)
	)
	local := func(line string) { // a goroutine may outlive the test
		mu.Lock()
		defer mu.Unlock()
		if !over {
			t.Log(line)
		}
	}
	r.Telemetry, stop = telemetry.New(context.Background(), telemetry.Options{Component: component, Version: "test", Local: local},
		telemetry.Parts{Metrics: r.reader, Logs: r.logs, Traces: r.spans})
	t.Cleanup(func() {
		stop(context.Background())
		mu.Lock()
		over = true
		mu.Unlock()
	})
	return r
}

type logRecorder struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (l *logRecorder) OnEmit(_ context.Context, r *sdklog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r.Clone())
	return nil
}
func (*logRecorder) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (*logRecorder) Shutdown(context.Context) error                         { return nil }
func (*logRecorder) ForceFlush(context.Context) error                       { return nil }

// Value returns the sum of the metric's data points whose attributes include
// attrs: a counter's or gauge's value, or a histogram's number of
// measurements. ok is false if there is none.
func (r *Recorder) Value(name string, attrs ...attribute.KeyValue) (v float64, ok bool) {
	r.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &rm); err != nil {
		r.t.Fatal(err)
	}
	add := func(set attribute.Set, x float64) {
		for _, a := range attrs {
			if got, found := set.Value(a.Key); !found || got != a.Value {
				return
			}
		}
		v, ok = v+x, true
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					add(p.Attributes, float64(p.Value))
				}
			case metricdata.Sum[float64]:
				for _, p := range d.DataPoints {
					add(p.Attributes, p.Value)
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					add(p.Attributes, float64(p.Value))
				}
			case metricdata.Gauge[float64]:
				for _, p := range d.DataPoints {
					add(p.Attributes, p.Value)
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					add(p.Attributes, float64(p.Count))
				}
			default:
				r.t.Fatalf("%s: unexpected %T", name, d)
			}
		}
	}
	return v, ok
}

// Want checks a metric's value (see Value).
func (r *Recorder) Want(want float64, name string, attrs ...attribute.KeyValue) {
	r.t.Helper()
	if got, ok := r.Value(name, attrs...); !ok || got != want {
		r.t.Errorf("%s%v = %v (present: %v), want %v", name, attrs, got, ok, want)
	}
}

// AttributeKeys returns the keys used by the metrics whose name starts with
// prefix, sorted.
func (r *Recorder) AttributeKeys(prefix string) []string {
	r.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &rm); err != nil {
		r.t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if d, ok := m.Data.(metricdata.Histogram[float64]); ok && strings.HasPrefix(m.Name, prefix) {
				for _, p := range d.DataPoints {
					for _, kv := range p.Attributes.ToSlice() {
						keys[string(kv.Key)] = true
					}
				}
			}
		}
	}
	var out []string
	for k := range keys {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Spans returns the ended spans with this name.
func (r *Recorder) Spans(name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range r.AllSpans() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

// AllSpans returns every ended span.
func (r *Recorder) AllSpans() []sdktrace.ReadOnlySpan { return r.spans.Ended() }

// Events returns the names of a span's events.
func Events(s sdktrace.ReadOnlySpan) []string {
	var out []string
	for _, e := range s.Events() {
		out = append(out, e.Name)
	}
	return out
}

// Attr returns a span's attribute as text, "" if it is not set.
func Attr(s sdktrace.ReadOnlySpan, key string) string {
	for _, a := range s.Attributes() {
		if string(a.Key) == key {
			return a.Value.String()
		}
	}
	return ""
}

// Log is one log record.
type Log struct {
	Severity, Body string
	Attrs          map[string]string
	TraceID        string
}

// Logs returns the log records whose text contains substr.
func (r *Recorder) Logs(substr string) []Log {
	r.logs.mu.Lock()
	defer r.logs.mu.Unlock()
	var out []Log
	for _, rec := range r.logs.records {
		l := Log{Severity: rec.Severity().String(), Body: rec.Body().AsString(), Attrs: map[string]string{}}
		if rec.TraceID().IsValid() {
			l.TraceID = rec.TraceID().String()
		}
		rec.WalkAttributes(func(kv attribute.KeyValue) bool { l.Attrs[string(kv.Key)] = kv.Value.String(); return true })
		if strings.Contains(l.Body, substr) {
			out = append(out, l)
		}
	}
	return out
}
