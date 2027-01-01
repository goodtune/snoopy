package attest

import (
	"context"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"snoopy/internal/telemetry"
)

// instruments are the attestor's metrics, besides those of the heartbeat.
// docs/telemetry.md lists them; keep the two in sync.
type instruments struct {
	tracer   trace.Tracer
	failures metric.Int64Counter
	duration metric.Float64Histogram
	state    atomic.Pointer[State]
}

func newInstruments(t *telemetry.Telemetry) *instruments {
	in := &instruments{tracer: t.Tracer}
	// An instrument with a valid, constant name cannot fail.
	in.failures, _ = t.Meter.Int64Counter("snoopy.attest.check.failures", metric.WithUnit("{failure}"),
		metric.WithDescription("Failed checks, by reason; counted in every evaluation"))
	in.duration, _ = t.Meter.Float64Histogram("snoopy.attest.evaluation.duration", metric.WithUnit("s"),
		metric.WithDescription("Time to run all checks once"),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30))
	_, _ = t.Meter.Int64ObservableGauge("snoopy.attest.state", metric.WithUnit("1"),
		metric.WithDescription("1 for the attested state, 0 for the others"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			now := in.state.Load()
			if now == nil {
				return nil
			}
			for _, s := range []State{StateRecording, StateLocked, StateNoSession, StateDegraded, StateAbsent} {
				var v int64
				if s == *now {
					v = 1
				}
				o.Observe(v, metric.WithAttributes(attribute.String("state", string(s))))
			}
			return nil
		}))
	return in
}

// evaluated records the result, also in the span that step started. The details
// of the checks contain paths, and stay here.
func (in *instruments) evaluated(ctx context.Context, began time.Time, ev *Evaluation) {
	in.duration.Record(ctx, time.Since(began).Seconds())
	in.state.Store(&ev.State)
	for _, c := range ev.Checks {
		if c.Status != StatusFail {
			continue
		}
		for _, reason := range c.Reasons {
			in.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("check", c.Name), attribute.String("reason", reason)))
		}
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("snoopy.attest.state", string(ev.State)), attribute.StringSlice("snoopy.attest.reasons", ev.Reasons))
}
