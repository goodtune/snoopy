package hub

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"snoopy/internal/hub/registry"
	"snoopy/internal/telemetry"
)

// instruments are the hub's own metrics, besides the HTTP ones.
// docs/telemetry.md lists them; keep the two in sync. Neither desktops nor
// viewers are told apart in them.
type instruments struct {
	reconnects    metric.Int64Counter
	probeFailures metric.Int64Counter
	// archiveRequests counts the questions to the cameras' archives.
	archiveRequests metric.Int64Counter
}

func archiveAttributes(operation, via, result string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("operation", operation), attribute.String("via", via), attribute.String("result", result))
}

func newInstruments(t *telemetry.Telemetry, reg *registry.Registry, viewers func() int64) *instruments {
	in := &instruments{}
	// An instrument with a valid, constant name cannot fail.
	in.reconnects, _ = t.Meter.Int64Counter("snoopy.hub.upstream.reconnects", metric.WithUnit("{attempt}"),
		metric.WithDescription("Times that a desktop's event stream was requested again after it failed or ended"))
	in.probeFailures, _ = t.Meter.Int64Counter("snoopy.hub.probe.failures", metric.WithUnit("{probe}"),
		metric.WithDescription("Health checks that a desktop did not answer"))
	in.archiveRequests, _ = t.Meter.Int64Counter("snoopy.hub.archive.requests", metric.WithUnit("{request}"),
		metric.WithDescription("Questions to the archives of the desktops"))
	_, _ = t.Meter.Int64ObservableGauge("snoopy.hub.services", metric.WithUnit("{desktop}"),
		metric.WithDescription("Desktops that the hub knows, by whether they answer"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			n := map[bool]int64{}
			for _, s := range reg.List() {
				n[s.Online]++
			}
			for _, online := range []bool{true, false} {
				o.Observe(n[online], metric.WithAttributes(attribute.Bool("online", online)))
			}
			return nil
		}))
	_, _ = t.Meter.Int64ObservableGauge("snoopy.hub.viewers", metric.WithUnit("{stream}"),
		metric.WithDescription("Event streams that browsers have open"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(viewers())
			return nil
		}))
	return in
}
