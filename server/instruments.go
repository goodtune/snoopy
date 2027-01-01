package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"snoopy/internal/telemetry"
)

// How a request to start a recording ended: the "result" attribute of
// snoopy.recorder.segment.starts.
const (
	startOK       = "ok"
	startTimeout  = "timeout" // never answered; its connection was replaced
	startRefused  = "refused"
	startLockdown = "lockdown" // saving to disk is disabled for the session
)

// instruments are the recorder's log and metrics. docs/telemetry.md lists
// them; keep the two in sync.
type instruments struct {
	*telemetry.Telemetry
	log *slog.Logger

	starts          metric.Int64Counter
	startDuration   metric.Float64Histogram
	stallRestarts   metric.Int64Counter
	framesDecoded   metric.Int64Counter
	decoderRestarts metric.Int64Counter

	// The current state, for the gauges.
	recording, locked, pending atomic.Bool
	feed                       atomic.Pointer[feedState]
}

// feedState is how the live picture for snoopy-camera is doing. There is none
// if it is not decoded at all.
type feedState struct {
	lastFrame        func() (uint64, time.Time)
	connected, stale atomic.Bool
}

// stdLog is what is used without telemetry from realMain (in tests).
var stdLog = sync.OnceValue(func() *instruments { return newInstruments(telemetry.Nop(telemetry.Logf(log.Printf))) })

func newInstruments(t *telemetry.Telemetry) *instruments {
	in := &instruments{Telemetry: t, log: t.Log}
	// An instrument with a valid, constant name cannot fail.
	counter := func(name, unit, text string) metric.Int64Counter {
		c, _ := t.Meter.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(text))
		return c
	}
	in.starts = counter("snoopy.recorder.segment.starts", "{start}", "Requests to GNOME Shell to start a recording, by how they ended")
	in.startDuration, _ = t.Meter.Float64Histogram("snoopy.recorder.segment.start.duration", metric.WithUnit("s"),
		metric.WithDescription("Time until GNOME Shell answered a request to start a recording"),
		metric.WithExplicitBucketBoundaries(0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600))
	in.stallRestarts = counter("snoopy.recorder.stall.restarts", "{restart}", "Segments started because the file of the last one stopped growing")
	in.framesDecoded = counter("snoopy.recorder.frames.decoded", "{frame}", "Pictures decoded from the recording for snoopy-camera")
	in.decoderRestarts = counter("snoopy.recorder.decoder.restarts", "{restart}", "Restarts of the decoder within one recording")

	gauge := func(name, text string, read func() (value, known bool)) {
		_, _ = t.Meter.Int64ObservableGauge(name, metric.WithUnit("1"), metric.WithDescription(text),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				if v, known := read(); known {
					o.Observe(oneIf(v))
				}
				return nil
			}))
	}
	gauge("snoopy.recorder.recording", "1 while the session is being recorded", func() (bool, bool) { return in.recording.Load(), true })
	gauge("snoopy.recorder.session.locked", "1 while the session is locked", func() (bool, bool) { return in.locked.Load(), true })
	gauge("snoopy.recorder.start.pending", "1 while GNOME Shell has not answered a request to start a recording", func() (bool, bool) { return in.pending.Load(), true })
	gauge("snoopy.recorder.camera.connected", "1 while pictures are sent to snoopy-camera", func() (bool, bool) {
		f := in.feed.Load()
		return f != nil && f.connected.Load(), f != nil
	})
	gauge("snoopy.recorder.stale", "1 while the recording grows but no new picture of it is decoded", func() (bool, bool) {
		f := in.feed.Load()
		return f != nil && f.stale.Load(), f != nil
	})
	_, _ = t.Meter.Float64ObservableGauge("snoopy.recorder.frame.age", metric.WithUnit("s"), metric.WithDescription("Time since the last picture was decoded"),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			if f := in.feed.Load(); f != nil {
				if _, at := f.lastFrame(); !at.IsZero() {
					o.Observe(time.Since(at).Seconds())
				}
			}
			return nil
		}))
	return in
}

func oneIf(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func result(r string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("result", r))
}

// recordingAttr names a recording in the log, without its directory.
func recordingAttr(file string) slog.Attr { return slog.String("recording", filepath.Base(file)) }

// startTelemetry sets up telemetry for this user's recorder. Everything about
// it comes from the process's environment; see useManagedEnv. The returned
// function has to be called before the process exits.
func startTelemetry() (*instruments, func()) {
	uid := os.Getuid()
	attrs := []attribute.KeyValue{attribute.Int("uid", uid)}
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		attrs = append(attrs, attribute.String("user", u.Username))
	}
	t, stop := telemetry.Setup(context.Background(), telemetry.Options{
		Component: "recorder", Version: buildVersion(), Instance: strconv.Itoa(uid), Attributes: attrs,
		Local: func(line string) { stderrLog.Print(line) },
	})
	restore := t.CaptureStdLog()
	return newInstruments(t), func() { stop(); restore() }
}

// stderrLog is the log that the operator reads.
var stderrLog = log.New(os.Stderr, "", log.LstdFlags)
