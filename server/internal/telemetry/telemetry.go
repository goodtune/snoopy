// Package telemetry gives every snoopy binary the same OpenTelemetry metrics,
// logs and traces. See docs/telemetry.md for what each component emits.
//
// Telemetry is off unless the standard OTEL_* environment variables name a
// collector, and it never gets in the way: queues are bounded and drop what
// does not fit, exports happen in the background with a timeout, a collector
// that is away is one line in the local log, and Setup cannot fail.
//
// What leaves the computer is limited here, for all components at once: text
// is stripped of paths and network addresses (scrub), and spans and HTTP
// metrics keep only the attributes in an allow list (filter.go).
package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
)

// ShutdownTimeout bounds how long a component that exits waits for its last
// telemetry to be delivered.
const ShutdownTimeout = 3 * time.Second

// awayTimeout is used instead if the collector was away before: waiting for
// it would only hold up a logout or a restart.
const awayTimeout = 500 * time.Millisecond

// Options describe the component.
type Options struct {
	// Component is the short name: recorder, camera, hub or attest. The
	// service is called snoopy-<component>.
	Component string
	Version   string
	// Instance tells apart several instances on one host; empty if there is
	// only ever one. Metrics backends use it to keep their series apart.
	Instance string
	// Attributes are added to the resource.
	Attributes []attribute.KeyValue
	// Local writes one line to the log that the operator reads (stderr, and
	// so the journal).
	Local func(line string)
}

// Telemetry is what a component logs, counts and traces with.
type Telemetry struct {
	// Log writes to the local log, and to the collector if there is one.
	Log    *slog.Logger
	Meter  metric.Meter
	Tracer trace.Tracer

	meters  metric.MeterProvider
	tracers trace.TracerProvider
	enabled bool
}

// Nop returns telemetry that goes nowhere but to log.
func Nop(log *slog.Logger) *Telemetry {
	return build("", log, noopmetric.NewMeterProvider(), nooptrace.NewTracerProvider())
}

func build(component string, log *slog.Logger, m metric.MeterProvider, t trace.TracerProvider) *Telemetry {
	scope := "snoopy/" + component
	return &Telemetry{Log: log, Meter: m.Meter(scope), Tracer: t.Tracer(scope), meters: m, tracers: t}
}

// Parts are the ends of the three pipelines. A nil one is switched off.
type Parts struct {
	Metrics sdkmetric.Reader
	Logs    sdklog.Processor
	Traces  sdktrace.SpanProcessor
}

// New builds telemetry on top of p. Setup does so with exporters; tests use
// it with in-memory ones. The returned function flushes and ends it.
func New(ctx context.Context, o Options, p Parts) (*Telemetry, func(context.Context)) {
	local := slog.Handler(localHandler{o.Local})
	var res *resource.Resource
	if p != (Parts{}) {
		res = newResource(ctx, o)
	}

	var (
		meters  metric.MeterProvider = noopmetric.NewMeterProvider()
		tracers trace.TracerProvider = nooptrace.NewTracerProvider()
		handler                      = local
		stops   []func(context.Context) error
	)
	if p.Metrics != nil {
		mp := sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res), sdkmetric.WithReader(p.Metrics), sdkmetric.WithView(httpView()),
			// An exemplar carries the attributes that a view has removed.
			sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter),
		)
		meters, stops = mp, append(stops, mp.Shutdown)
	}
	if p.Traces != nil {
		// The sampler comes from OTEL_TRACES_SAMPLER; without it every trace
		// is kept unless the caller's parent was not (there are few).
		tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithSpanProcessor(filterSpans{p.Traces}))
		tracers, stops = tp, append(stops, tp.Shutdown)
	}
	if p.Logs != nil {
		lp := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(p.Logs))
		handler, stops = fanout{local: local, remote: newRemote(o.Component, lp)}, append(stops, lp.Shutdown)
	}

	t := build(o.Component, slog.New(handler).With("component", o.Component), meters, tracers)
	t.enabled = p.Metrics != nil || p.Traces != nil
	return t, func(ctx context.Context) { stopAll(ctx, stops) }
}

// stopAll runs every stop at once, and returns no later than ctx ends, even
// if one of them does not notice.
func stopAll(ctx context.Context, stops []func(context.Context) error) {
	done := make(chan struct{}, len(stops))
	for _, stop := range stops {
		go func() { _ = stop(ctx); done <- struct{}{} }()
	}
	for range stops {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

func newResource(ctx context.Context, o Options) *resource.Resource {
	attrs := []attribute.KeyValue{
		semconv.ServiceName("snoopy-" + o.Component),
		semconv.ServiceNamespace("snoopy"),
		semconv.ServiceVersion(o.Version),
	}
	instance := o.Instance
	if host, err := os.Hostname(); err == nil {
		attrs = append(attrs, semconv.HostName(host))
		instance = strings.TrimSuffix(host+"/"+instance, "/")
	}
	attrs = append(attrs, semconv.ServiceInstanceID(instance))
	// The environment comes last, so that it wins. What can be read is used
	// even if something in it is invalid, which is reported.
	res, err := resource.New(ctx, resource.WithTelemetrySDK(), resource.WithAttributes(append(attrs, o.Attributes...)...), resource.WithFromEnv())
	if err != nil {
		otel.Handle(err)
	}
	return res
}

// Setup starts the component's telemetry as the OTEL_* environment says: a
// signal (metrics, logs, traces) is exported if it has an OTLP endpoint.
// Without any, nothing is created that could use the network or the
// processor. What is wrong with the settings is logged and never stops the
// component.
//
// The returned function must be called before the process exits. It delivers
// what is left, for up to ShutdownTimeout.
func Setup(ctx context.Context, o Options) (*Telemetry, func()) {
	return setup(ctx, o, os.Getenv, ShutdownTimeout)
}

func setup(ctx context.Context, o Options, getenv func(string) string, timeout time.Duration) (*Telemetry, func()) {
	warn := func(format string, args ...any) { o.Local("WARNING: telemetry: " + fmt.Sprintf(format, args...)) }
	wanted, problems := signals(getenv)
	for _, p := range problems {
		warn("%s", p)
	}
	if len(wanted) == 0 {
		t, stop := New(ctx, o, Parts{})
		return t, func() { stop(ctx) }
	}

	report := &reporter{local: o.Local}
	otel.SetErrorHandler(report)
	var (
		parts Parts
		on    []string
	)
	for _, signal := range wanted {
		var err error
		switch signal {
		case metrics:
			var e *otlpmetrichttp.Exporter
			if e, err = otlpmetrichttp.New(ctx); err == nil {
				parts.Metrics = sdkmetric.NewPeriodicReader(reportMetrics{e, report})
			}
		case logs:
			var e *otlploghttp.Exporter
			if e, err = otlploghttp.New(ctx); err == nil {
				parts.Logs = sdklog.NewBatchProcessor(reportLogs{e, report})
			}
		case traces:
			var e sdktrace.SpanExporter
			if e, err = otlptracehttp.New(ctx); err == nil {
				parts.Traces = sdktrace.NewBatchSpanProcessor(reportTraces{e, report})
			}
		}
		if err != nil {
			warn("no %s: %v", signal, err)
			continue
		}
		on = append(on, signal)
	}
	t, stop := New(ctx, o, parts)
	if len(on) > 0 {
		o.Local("Telemetry enabled: sending " + strings.Join(on, ", ") + " to the OpenTelemetry collector")
	}
	return t, func() {
		if report.end() {
			timeout = min(timeout, awayTimeout)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		stop(ctx)
	}
}

const (
	metrics = "metrics"
	logs    = "logs"
	traces  = "traces"
)

// signals returns those with a usable OTLP endpoint. The exporters read the
// same variables, but fall back to localhost where this does not.
func signals(getenv func(string) string) (on, problems []string) {
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	if strings.EqualFold(get("OTEL_SDK_DISABLED"), "true") {
		return nil, nil
	}
	for _, signal := range []string{metrics, logs, traces} {
		name := strings.ToUpper(signal)
		key := "OTEL_EXPORTER_OTLP_" + name + "_ENDPOINT"
		endpoint := get(key)
		if endpoint == "" {
			key = "OTEL_EXPORTER_OTLP_ENDPOINT"
			endpoint = get(key)
		}
		switch exporter := strings.ToLower(get("OTEL_" + name + "_EXPORTER")); {
		case endpoint == "" || exporter == "none":
			continue
		case exporter != "" && exporter != "otlp":
			problems = append(problems, fmt.Sprintf("no %s: OTEL_%s_EXPORTER must be otlp or none", signal, name))
			continue
		}
		if u, err := url.Parse(endpoint); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			// The value is not repeated: it may contain a password.
			problems = append(problems, fmt.Sprintf("no %s: %s must be an http:// or https:// URL", signal, key))
			continue
		}
		protocol := get("OTEL_EXPORTER_OTLP_" + name + "_PROTOCOL")
		if protocol == "" {
			protocol = get("OTEL_EXPORTER_OTLP_PROTOCOL")
		}
		if protocol != "" && protocol != "http/protobuf" {
			problems = append(problems, fmt.Sprintf("no %s: the OTLP protocol %q is not supported, only http/protobuf (usually on port 4318)", signal, protocol))
			continue
		}
		on = append(on, signal)
	}
	return on, problems
}
