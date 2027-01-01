package telemetry

import (
	"context"
	"fmt"
	"sync"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// reporter logs export problems, once per spell, and only locally: through
// the telemetry log they would cause more of themselves.
type reporter struct {
	local func(string)

	mu      sync.Mutex
	failing map[string]bool // by signal
	last    string          // other error
	ending  bool
}

// end makes r say nothing about what the shutdown itself cuts off. It reports
// whether the collector is away.
func (r *reporter) end() (away bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ending = true
	return len(r.failing) > 0
}

// exported notes the outcome of an export of signal. The error stops here:
// the SDK would hand it to Handle as well.
func (r *reporter) exported(signal string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	before := len(r.failing)
	if err == nil {
		if delete(r.failing, signal); before == 1 && len(r.failing) == 0 {
			r.local("Telemetry is being delivered again")
		}
		return
	}
	if r.failing == nil {
		r.failing = map[string]bool{}
	}
	r.failing[signal] = true
	if before == 0 {
		r.local(fmt.Sprintf("WARNING: telemetry cannot be delivered (%s); it is dropped until the collector is back, and nothing else is affected: %v",
			signal, err))
	}
}

// Handle implements otel.ErrorHandler for everything that is not an export.
func (r *reporter) Handle(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if msg := err.Error(); msg != r.last && !r.ending {
		r.last = msg
		r.local("WARNING: telemetry: " + msg)
	}
}

type reportMetrics struct {
	sdkmetric.Exporter
	to *reporter
}

func (e reportMetrics) Export(ctx context.Context, m *metricdata.ResourceMetrics) error {
	e.to.exported(metrics, e.Exporter.Export(ctx, m))
	return nil
}

type reportLogs struct {
	sdklog.Exporter
	to *reporter
}

func (e reportLogs) Export(ctx context.Context, r []sdklog.Record) error {
	if len(r) > 0 {
		e.to.exported(logs, e.Exporter.Export(ctx, r))
	}
	return nil
}

type reportTraces struct {
	sdktrace.SpanExporter
	to *reporter
}

func (e reportTraces) ExportSpans(ctx context.Context, s []sdktrace.ReadOnlySpan) error {
	if len(s) > 0 {
		e.to.exported(traces, e.SpanExporter.ExportSpans(ctx, s))
	}
	return nil
}
