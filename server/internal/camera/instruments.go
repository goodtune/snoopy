package camera

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"snoopy/internal/archive"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/remote"
	"snoopy/internal/camera/stills"
	"snoopy/internal/telemetry"
)

// states are the values of the attribute "state" of snoopy.camera.state, by
// the message that the camera shows instead of the screen.
var states = map[string]string{
	"":           "live",
	msgLocked:    "locked",
	msgNobody:    "no_session",
	msgNoPicture: "no_picture",
	msgWaiting:   "waiting",
	msgUnknown:   "unknown",
}

// instruments are the camera's log and metrics. docs/telemetry.md lists them;
// keep the two in sync. Viewers are never identified.
type instruments struct {
	*telemetry.Telemetry
	log *slog.Logger

	framesReceived  metric.Int64Counter
	onvifRequests   metric.Int64Counter
	authFailures    metric.Int64Counter
	motionEvents    metric.Int64Counter
	encoderRestarts metric.Int64Counter
	videoBytes      metric.Int64Counter
	framesDropped   metric.Int64Counter

	stillsSaved   metric.Int64Counter
	stillBytes    metric.Int64Counter
	stillsDropped metric.Int64Counter
	stillsDeleted metric.Int64Counter

	archiveRequests metric.Int64Counter

	activities        metric.Float64Counter
	activitySkipped   metric.Int64Counter
	inferenceDuration metric.Float64Histogram
	remoteRequests    metric.Int64Counter
	remoteTokens      metric.Int64Counter
	fallbacks         metric.Int64Counter

	// For the gauges. The functions are set while the parts are put
	// together, before observe.
	shown            atomic.Pointer[string]
	sources, readers func() int
}

func newInstruments(t *telemetry.Telemetry) *instruments {
	in := &instruments{Telemetry: t, log: t.Log}
	// An instrument with a valid, constant name cannot fail.
	counter := func(name, unit, text string) metric.Int64Counter {
		c, _ := t.Meter.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(text))
		return c
	}
	in.framesReceived = counter("snoopy.camera.frames.received", "{frame}", "Pictures received from recorders")
	in.onvifRequests = counter("snoopy.camera.onvif.requests", "{request}", "ONVIF requests, by service and result")
	in.authFailures = counter("snoopy.camera.auth.failures", "{attempt}", "Sign-ins with a wrong user name or password")
	in.motionEvents = counter("snoopy.camera.motion.events", "{event}", "Times that motion started")
	in.encoderRestarts = counter("snoopy.camera.encoder.restarts", "{restart}", "Times that the video encoder ended and was started again")
	in.videoBytes = counter("snoopy.camera.video.bytes", "By", "Video written to the disk")
	in.framesDropped = counter("snoopy.camera.video.frames.dropped", "{frame}", "Frames not saved because the disk was too slow")
	in.stillsSaved = counter("snoopy.camera.archive.frames.saved", "{frame}", "Classified pictures of the screen written to the disk")
	in.stillBytes = counter("snoopy.camera.archive.frames.bytes", "By", "Classified pictures of the screen written to the disk, in bytes")
	in.stillsDropped = counter("snoopy.camera.archive.frames.dropped", "{frame}", "Classified pictures of the screen that were not saved, by reason")
	in.stillsDeleted = counter("snoopy.camera.archive.frames.deleted", "{frame}", "Saved pictures of the screen that were deleted, by reason")
	in.archiveRequests = counter("snoopy.camera.archive.requests", "{request}", "Questions to the archive of saved video and frames, by operation, by how they came and by result")
	in.activities, _ = t.Meter.Float64Counter("snoopy.camera.activity.classifications", metric.WithUnit("{classification}"),
		metric.WithDescription("Completed classifications of the screen, by activity and by where the model runs; 0.5 for each of two activities that share the screen"))
	in.activitySkipped = counter("snoopy.camera.activity.skipped", "{sample}", "Samples of the screen for which the model did not run, by reason")
	in.inferenceDuration, _ = t.Meter.Float64Histogram("snoopy.camera.activity.inference.duration", metric.WithUnit("s"),
		metric.WithDescription("Time that the model took for one picture; for a remote one, the whole request"),
		metric.WithExplicitBucketBoundaries(0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.25, 0.5, 1, 2.5, 5, 10, 30))
	in.remoteRequests = counter("snoopy.camera.activity.remote.requests", "{request}", "Pictures for the remote model, by result")
	in.remoteTokens = counter("snoopy.camera.activity.remote.tokens", "{token}", "Tokens that the remote model charged for, by type")
	in.fallbacks = counter("snoopy.camera.activity.fallbacks", "{classification}", "Times that the local model was used because the remote one failed")
	return in
}

// stillSaved, stillDropped and stillDeleted are told about the pictures that
// were classified (stills.Options).
func (in *instruments) stillSaved(n int) {
	in.stillsSaved.Add(context.Background(), 1)
	in.stillBytes.Add(context.Background(), int64(n))
}

func (in *instruments) stillDropped(why stills.Reason) {
	in.stillsDropped.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", string(why))))
}

func (in *instruments) stillDeleted(why stills.Reason) {
	in.stillsDeleted.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", string(why))))
}

func (in *instruments) archiveRequest(ctx context.Context, operation, via, result string) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("snoopy.archive.operation", operation), attribute.String("snoopy.archive.result", result))
	in.archiveRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("via", via), attribute.String("result", result)))
}

// Classified, Inferred and Skipped implement activity.Metrics.
func (in *instruments) Classified(a activity.Activity, s activity.Source, share float64) {
	in.activities.Add(context.Background(), share, metric.WithAttributes(attribute.String("activity", string(a)), attribute.String("source", string(s))))
}

func (in *instruments) Inferred(s activity.Source, d time.Duration) {
	in.inferenceDuration.Record(context.Background(), d.Seconds(), metric.WithAttributes(attribute.String("source", string(s))))
}

func (in *instruments) Skipped(why activity.Skip) {
	in.activitySkipped.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", string(why))))
}

// RemotePaused and FellBack implement activity.FallbackMetrics.
func (in *instruments) RemotePaused() { in.remoteRequest(context.Background(), remote.Paused) }

func (in *instruments) FellBack() { in.fallbacks.Add(context.Background(), 1) }

func (in *instruments) remoteRequest(ctx context.Context, o remote.Outcome) {
	in.remoteRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("result", string(o))))
}

// beginRemote is remote.Options.Begin: a span and the counters for each
// request to the remote model. What the model answered is not in the span.
func (in *instruments) beginRemote(ctx context.Context) (context.Context, func(remote.Exchange)) {
	ctx, span := in.Tracer.Start(ctx, "snoopy.camera.activity.remote", trace.WithSpanKind(trace.SpanKindClient))
	return ctx, func(x remote.Exchange) {
		defer span.End()
		span.SetAttributes(attribute.String("snoopy.activity.remote.result", string(x.Outcome)))
		if x.Status != 0 {
			span.SetAttributes(attribute.Int("http.response.status_code", x.Status))
		}
		if x.Outcome != remote.OK {
			span.SetStatus(codes.Error, string(x.Outcome))
		}
		in.remoteRequest(ctx, x.Outcome)
		for kind, n := range map[string]int64{"input": x.InputTokens, "output": x.OutputTokens} {
			if n > 0 {
				in.remoteTokens.Add(ctx, n, metric.WithAttributes(attribute.String("type", kind)))
			}
		}
	}
}

// observe starts reporting the gauges.
func (in *instruments) observe() {
	gauge := func(name, unit, text string, read metric.Int64Callback) {
		_, _ = in.Meter.Int64ObservableGauge(name, metric.WithUnit(unit), metric.WithDescription(text), metric.WithInt64Callback(read))
	}
	gauge("snoopy.camera.sources", "{recorder}", "Recorders that are connected", func(_ context.Context, o metric.Int64Observer) error {
		o.Observe(int64(in.sources()))
		return nil
	})
	gauge("snoopy.camera.rtsp.readers", "{reader}", "RTSP clients that are watching", func(_ context.Context, o metric.Int64Observer) error {
		o.Observe(int64(in.readers()))
		return nil
	})
	gauge("snoopy.camera.state", "1", "1 for what the camera shows now, 0 for the other states", func(_ context.Context, o metric.Int64Observer) error {
		now := in.shown.Load()
		for msg, state := range states {
			var v int64
			if now != nil && *now == msg {
				v = 1
			}
			o.Observe(v, metric.WithAttributes(attribute.String("state", state)))
		}
		return nil
	})
}

// show notes the message that is shown, "" for the screen.
func (in *instruments) show(msg string) {
	if s := in.shown.Load(); s == nil || *s != msg {
		in.shown.Store(&msg)
	}
}

func (in *instruments) authFailed(service string) {
	in.authFailures.Add(context.Background(), 1, metric.WithAttributes(attribute.String("service", service)))
}

func (in *instruments) onvifRequest(ctx context.Context, service, action, result string) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("snoopy.onvif.service", service), attribute.String("snoopy.onvif.action", action), attribute.String("snoopy.onvif.result", result))
	in.onvifRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("service", service), attribute.String("result", result)))
}

// http records the requests to the camera. The pictures that snoopy-hub
// fetches all the time get a span only if the hub sent a trace: then somebody
// is waiting for that one.
func (in *instruments) http(h http.Handler) http.Handler {
	routed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = route(r.URL.Path)
		h.ServeHTTP(w, r)
	})
	return in.Handler(routed, func(r *http.Request) telemetry.Coverage {
		switch {
		case r.URL.Path == "/sse/image":
			return telemetry.None // see webAPI.events
		case strings.HasPrefix(r.URL.Path, "/images/") && !telemetry.Traced(r):
			return telemetry.MetricsOnly
		}
		return telemetry.Full
	})
}

// route names a request's path without what varies, "" if it is not ours.
func route(path string) string {
	switch {
	case path == "/onvif/device_service", path == "/onvif/media_service", path == "/onvif/event_service", path == "/onvif/snapshot.jpg":
		return path
	case strings.HasPrefix(path, "/onvif/subscription/"):
		return "/onvif/subscription/{id}"
	case strings.HasPrefix(path, "/images/"):
		return "/images/{file}"
	case slices.Contains(archive.Routes, path), path == archive.DownloadPath, path == archive.MCPPath:
		return path
	}
	return ""
}
