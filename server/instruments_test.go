package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"snoopy/internal/telemetry"
	"snoopy/internal/telemetry/telemetrytest"
)

// logTo returns instruments that only log, to logf.
func logTo(logf func(string, ...any)) *instruments {
	return newInstruments(telemetry.Nop(telemetry.Logf(logf)))
}

// watched returns instruments whose telemetry is recorded.
func watched(t *testing.T) (*instruments, *telemetrytest.Recorder) {
	rec := telemetrytest.New(t, "recorder")
	return newInstruments(rec.Telemetry), rec
}

const (
	startsMetric = "snoopy.recorder.segment.starts"
	tookMetric   = "snoopy.recorder.segment.start.duration"
)

func resultAttr(s string) attribute.KeyValue { return attribute.String("result", s) }

func TestTelemetryOfStartsAndRotation(t *testing.T) {
	in, rec := watched(t)
	a, b, _ := newFakePair()
	a.file, b.file = "/home/someone/Videos/a.webm", "/home/someone/Videos/b.webm"
	stop := runLoop(t, loopConfig{segment: 100 * time.Millisecond, healthCheck: time.Hour, in: in}, a, b)
	waitFor(t, 5*time.Second, "the switch", func() bool { return len(rec.Spans("snoopy.recorder.rotation")) >= 1 })
	rec.Want(1, "snoopy.recorder.recording")
	rec.Want(0, "snoopy.recorder.session.locked")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	rec.Want(0, "snoopy.recorder.recording")
	n, _ := rec.Value(startsMetric, resultAttr("ok"))
	if took, _ := rec.Value(tookMetric, resultAttr("ok")); n < 2 || took != n {
		t.Errorf("%v starts, %v durations", n, took)
	}

	starts, rotation := rec.Spans("snoopy.recorder.start"), rec.Spans("snoopy.recorder.rotation")[0]
	if why := telemetrytest.Attr(starts[0], "snoopy.start.reason"); why != whyFirst || starts[0].Parent().IsValid() {
		t.Errorf("first start: reason %q, parent %v", why, starts[0].Parent())
	}
	if starts[1].Parent().SpanID() != rotation.SpanContext().SpanID() || telemetrytest.Attr(starts[1], "snoopy.start.reason") != whySegment {
		t.Errorf("the second start is not part of the rotation: %v", starts[1].Attributes())
	}
	l := rec.Logs("Started recording")
	if len(l) != 1 || l[0].Body != "Started recording: a.webm" || l[0].Attrs["recording"] != "a.webm" || l[0].Attrs["component"] != "recorder" ||
		l[0].TraceID != starts[0].SpanContext().TraceID().String() {
		t.Errorf("log = %+v", l)
	}
	for _, l := range rec.Logs("") {
		if strings.Contains(l.Attrs["recording"]+l.Body, "someone") {
			t.Errorf("directory in %+v", l)
		}
	}
}

func TestTelemetryOfLateAndUnansweredStarts(t *testing.T) {
	t.Run("adopted", func(t *testing.T) {
		in, rec := watched(t)
		a, b, _ := newFakePair()
		answer := slowShell(t, a, b)
		stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, startTimeout: 10 * time.Millisecond, giveUp: time.Hour, in: in}, a, b)
		waitFor(t, time.Second, "the timeout", func() bool { return len(rec.Logs("has not answered")) == 1 })
		rec.Want(1, "snoopy.recorder.start.pending")
		rec.Want(0, "snoopy.recorder.recording")
		answer(nil)
		waitFor(t, time.Second, "the start", func() bool { return len(rec.Spans("snoopy.recorder.start")) == 1 })
		if got := telemetrytest.Events(rec.Spans("snoopy.recorder.start")[0]); !slices.Equal(got, []string{"timeout", "adopted"}) {
			t.Errorf("events = %v", got)
		}
		rec.Want(1, startsMetric, resultAttr("ok"))
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		rec.Want(0, "snoopy.recorder.start.pending")
	})
	t.Run("given up", func(t *testing.T) {
		in, rec := watched(t)
		a, b, _ := newFakePair()
		slowShell(t, a, b)
		stop := runLoop(t, loopConfig{
			segment: time.Hour, healthCheck: time.Hour, retryDelay: time.Hour,
			startTimeout: 10 * time.Millisecond, giveUp: 20 * time.Millisecond, in: in,
		}, a, b)
		waitFor(t, time.Second, "giving up", func() bool { return len(rec.Spans("snoopy.recorder.start")) == 1 })
		s := rec.Spans("snoopy.recorder.start")[0]
		if got := telemetrytest.Events(s); !slices.Equal(got, []string{"timeout", "retry"}) || s.Status().Code != codes.Error {
			t.Errorf("events = %v, status %v", got, s.Status())
		}
		rec.Want(1, startsMetric, resultAttr("timeout"))
		rec.Want(1, tookMetric, resultAttr("timeout"))
		if err := stop(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		in, rec := watched(t)
		a, b, _ := newFakePair()
		slowShell(t, a, b)
		stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, in: in}, a, b)
		waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		if s := rec.Spans("snoopy.recorder.start"); len(s) != 1 || !slices.Equal(telemetrytest.Events(s[0]), []string{"canceled"}) {
			t.Errorf("spans = %v", s)
		}
	})
}

func TestTelemetryOfRefusedStarts(t *testing.T) {
	for how, err := range map[string]error{"refused": errors.New("open /home/someone/x.webm: no space"), "lockdown": errSaveToDiskDisabled} {
		t.Run(how, func(t *testing.T) {
			in, rec := watched(t)
			a, b, _ := newFakePair()
			a.setStartErr(err)
			b.setStartErr(err)
			stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, retryDelay: time.Hour, lockdownRetry: time.Hour, in: in}, a, b)
			waitFor(t, time.Second, "the refusal", func() bool { return len(rec.Spans("snoopy.recorder.start")) == 1 })
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			rec.Want(1, startsMetric, resultAttr(how))
			s := rec.Spans("snoopy.recorder.start")[0]
			if s.Status().Code != codes.Error || !slices.Equal(telemetrytest.Events(s), []string{"retry"}) || telemetrytest.Attr(s, "snoopy.start.result") != how {
				t.Errorf("status %v, events %v, %v", s.Status(), telemetrytest.Events(s), s.Attributes())
			}
			if how == "refused" && s.Status().Description != "open x.webm: no space" {
				t.Errorf("description = %q", s.Status().Description)
			}
			if l := rec.Logs(""); !slices.ContainsFunc(l, func(l telemetrytest.Log) bool { return l.Severity == "WARN" }) {
				t.Errorf("no warning in %+v", l)
			}
		})
	}
}

func TestTelemetryOfFallback(t *testing.T) {
	in, rec := watched(t)
	a, b, _ := newFakePair()
	b.setStartErr(errors.New("one at a time"))
	stop := runLoop(t, loopConfig{segment: 50 * time.Millisecond, healthCheck: time.Hour, in: in}, a, b)
	waitFor(t, 5*time.Second, "the switch", func() bool { return len(rec.Spans("snoopy.recorder.rotation")) >= 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	rotation := rec.Spans("snoopy.recorder.rotation")[0]
	if !slices.Equal(telemetrytest.Events(rotation), []string{"fallback"}) || rotation.Status().Code == codes.Error {
		t.Errorf("rotation: %v, %v", telemetrytest.Events(rotation), rotation.Status())
	}
	var in1 []string
	for _, s := range rec.Spans("snoopy.recorder.start") {
		if s.Parent().SpanID() == rotation.SpanContext().SpanID() {
			in1 = append(in1, telemetrytest.Attr(s, "snoopy.start.reason")+" "+telemetrytest.Attr(s, "snoopy.start.result"))
		}
	}
	slices.Sort(in1)
	if !slices.Equal(in1, []string{"fallback ok", "segment refused"}) {
		t.Errorf("starts in the rotation = %v", in1)
	}
}

func TestTelemetryOfLockAndStall(t *testing.T) {
	in, rec := watched(t)
	a, b, _ := newFakePair()
	ev := newFakeEvents(true)
	stop := runLoop(t, loopConfig{
		segment: time.Hour, healthCheck: 2 * time.Millisecond, stallTimeout: 30 * time.Millisecond, events: ev, in: in,
		stat: func(string) (os.FileInfo, error) { return fakeInfo{size: 1}, nil },
	}, a, b)
	waitFor(t, time.Second, "the lock", func() bool { return len(rec.Logs("Session is locked")) == 1 })
	rec.Want(1, "snoopy.recorder.session.locked")
	rec.Want(0, "snoopy.recorder.recording")
	ev.ch <- evUnlocked
	waitFor(t, 5*time.Second, "a stall", func() bool { n, _ := rec.Value("snoopy.recorder.stall.restarts"); return n >= 1 })
	rec.Want(0, "snoopy.recorder.session.locked")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestTelemetryOfLivePicture(t *testing.T) {
	in, rec := watched(t)
	if _, ok := rec.Value("snoopy.recorder.frame.age"); ok {
		t.Error("a frame age although nothing is decoded")
	}
	if _, ok := rec.Value("snoopy.recorder.camera.connected"); ok {
		t.Error("a connection state although nothing is sent")
	}
	f := &frameFollower{in: in}
	feed := &feedState{lastFrame: f.LastFrame}
	in.feed.Store(feed)
	if _, ok := rec.Value("snoopy.recorder.frame.age"); ok {
		t.Error("a frame age before the first frame")
	}
	f.set([]byte("jpeg"))
	f.at = f.at.Add(-time.Minute)
	if age, ok := rec.Value("snoopy.recorder.frame.age"); !ok || age < 60 || age > 90 {
		t.Errorf("frame age = %v, %v", age, ok)
	}
	rec.Want(1, "snoopy.recorder.frames.decoded")
	rec.Want(0, "snoopy.recorder.camera.connected")
	feed.connected.Store(true)
	rec.Want(1, "snoopy.recorder.camera.connected")

	r := newStaleRig()
	r.m.onStale = feed.stale.Store
	r.pass(time.Minute, true, true)
	rec.Want(0, "snoopy.recorder.stale")
	r.pass(3*time.Minute, false, true)
	rec.Want(1, "snoopy.recorder.stale")
	r.pass(time.Minute, true, true)
	rec.Want(0, "snoopy.recorder.stale")
}

func TestTelemetryOfDecoderRestarts(t *testing.T) {
	in, rec := watched(t)
	path := filepath.Join(t.TempDir(), "a.webm")
	if err := os.WriteFile(path, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &frameFollower{ffmpeg: "false", every: time.Second, poll: time.Millisecond, backoff: time.Millisecond, in: in}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.followFile(ctx, path) }()
	waitFor(t, 5*time.Second, "restarts", func() bool {
		n, _ := rec.Value("snoopy.recorder.decoder.restarts", attribute.String("reason", "failed"))
		return n >= 2
	})
	cancel()
	<-done
}

func TestManagedTelemetryEnv(t *testing.T) {
	file := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318", "OTEL_RESOURCE_ATTRIBUTES": "site=home"}
	unset, ignored := managedTelemetryEnv(file, []string{
		"HOME=/home/someone", "PATH=/usr/bin", "OTELX=1",
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318", // from systemd
		"OTEL_RESOURCE_ATTRIBUTES=site=elsewhere",
		"OTEL_SDK_DISABLED=true", "OTEL_LOGS_EXPORTER=",
		"HTTPS_PROXY=http://127.0.0.1:1", "http_proxy=http://127.0.0.1:1", "SSL_CERT_FILE=/tmp/ca.pem", "USER=someone-else",
	})
	slices.Sort(unset)
	if want := []string{
		"HTTPS_PROXY", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_LOGS_EXPORTER", "OTEL_RESOURCE_ATTRIBUTES", "OTEL_SDK_DISABLED",
		"SSL_CERT_FILE", "USER", "http_proxy",
	}; !slices.Equal(unset, want) {
		t.Errorf("unset = %v", unset)
	}
	if want := []string{"OTEL_RESOURCE_ATTRIBUTES", "OTEL_SDK_DISABLED"}; !slices.Equal(ignored, want) {
		t.Errorf("ignored = %v", ignored)
	}
}

func TestUseManagedEnv(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://elsewhere.example.net")
	t.Setenv("OTEL_SERVICE_NAME", "") // restored after the test
	t.Setenv("USER", os.Getenv("USER"))
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Setenv(k, os.Getenv(k))
	}
	useManagedEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318", "OTEL_SERVICE_NAME": "x"})
	if _, set := os.LookupEnv("OTEL_SDK_DISABLED"); set || os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "http://127.0.0.1:4318" || os.Getenv("OTEL_SERVICE_NAME") != "x" {
		t.Errorf("environment: %v", os.Environ())
	}
}

// Only a file that turns managed mode on decides about telemetry.
func TestResolveConfigTelemetry(t *testing.T) {
	values := map[string]string{"SNOOPY_MANAGED": "1", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318", "SNOOPY_SEGMENT": "10m"}
	for name, tt := range map[string]struct {
		mf   managedFile
		want int
	}{
		"managed":         {managedFile{path: "f", values: values, mode: 0o644}, 1},
		"not root's":      {managedFile{path: "f", values: values, mode: 0o644, uid: 1000}, 0},
		"no managed mode": {managedFile{path: "f", values: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "x"}, mode: 0o644}, 0},
	} {
		res, err := resolveConfig(tt.mf, lookupMap(nil), nil, os.Stderr)
		if err != nil || len(res.telemetry) != tt.want {
			t.Errorf("%s: telemetry = %v, %v", name, res.telemetry, err)
		}
	}
}

// TestRecorderProcess is not a test: TestStderrWithTelemetry runs it as the
// recorder.
func TestRecorderProcess(*testing.T) {
	if os.Getenv("SNOOPY_TEST_PROCESS") == "1" {
		os.Args = os.Args[:1]
		os.Exit(realMain())
	}
}

// With telemetry, stderr has what is wrong with the configuration and why the
// recorder ended, and next to nothing else.
func TestStderrWithTelemetry(t *testing.T) {
	if _, err := os.Stat(managedConfigPath); err == nil {
		t.Skip("this computer has a managed configuration")
	}
	c := telemetrytest.NewLogReceiver(t)
	none := "unix:path=" + filepath.Join(t.TempDir(), "none")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecorderProcess$")
	cmd.Env = append(os.Environ(), "SNOOPY_TEST_PROCESS=1", "SNOOPY_RTSP_PORT=8554",
		"DBUS_SESSION_BUS_ADDRESS="+none, "DBUS_SYSTEM_BUS_ADDRESS="+none)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	got := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(got) != 3 || !strings.Contains(got[0], "logs are exported over OTLP to "+c.Listener.Addr().String()) ||
		!strings.Contains(got[1], "SNOOPY_RTSP_PORT") || !strings.Contains(got[2], "ERROR: ConnectSessionBus") {
		t.Errorf("stderr = %q", got)
	}
	sent := strings.Join(c.Lines(), "\n")
	for _, want := range []string{"SNOOPY_RTSP_PORT", " starting", "ConnectSessionBus"} {
		if !strings.Contains(sent, want) {
			t.Errorf("the collector has no %q: %q", want, sent)
		}
	}
}
