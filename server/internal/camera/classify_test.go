package camera

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"image"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/remote"
	"snoopy/internal/camera/activity/remote/remotetest"
	"snoopy/internal/telemetry/telemetrytest"
)

// Whatever is wrong with the model, the log names the command that helps.
func TestWhyOff(t *testing.T) {
	cfg := Config{ActivityModel: activity.DefaultDir}
	other := Config{ActivityModel: t.TempDir()}
	for name, c := range map[string]struct {
		cfg  Config
		err  error
		want string
	}{
		"no model":      {cfg, fmt.Errorf("%w: open", activity.ErrNoModel), "there is no model; run: sudo snoopy-camera fetch-model, then restart the camera"},
		"elsewhere":     {other, fmt.Errorf("%w: open", activity.ErrNoModel), "sudo snoopy-camera fetch-model --dir " + other.ActivityModel},
		"stale":         {cfg, &activity.StaleError{Source: activity.Fetched}, "another version of snoopy-camera; run: sudo snoopy-camera fetch-model, then"},
		"stale, theirs": {cfg, fmt.Errorf("x: %w", &activity.StaleError{Source: activity.Imported}), "run snoopy-camera import-model again"},
		"not built":     {cfg, activity.ErrNotBuilt, "not built into"},
	} {
		if got := whyOff(c.cfg, c.err); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestClassifyWithoutAModel(t *testing.T) {
	in, rec := watched(t)
	cfg := testConfig(t)
	cfg.ActivityModel = t.TempDir()
	// It returns by itself, and the camera goes on.
	classify(t.Context(), cfg, func() *activity.Frame { t.Error("sampled"); return nil }, nil, newOnDemand(0), in)
	if got := rec.Logs("activity classification is off"); len(got) != 1 || got[0].Severity != "WARN" {
		t.Errorf("logs: %+v", got)
	}
	if n, ok := rec.Value("snoopy.camera.activity.classifications"); ok {
		t.Errorf("%v classifications", n)
	}
}

func TestActivityMetrics(t *testing.T) {
	in, rec := watched(t)
	var m activity.Metrics = in
	m.Classified(activity.Gaming, activity.Local, 1)
	m.Classified(activity.Gaming, activity.Local, 1)
	m.Classified(activity.Gaming, activity.Remote, 0.5)
	m.Classified(activity.SoftwareDevelopment, activity.Remote, 0.5)
	m.Classified(activity.Unknown, activity.Local, 1)
	m.Inferred(activity.Local, 50*time.Millisecond)
	m.Inferred(activity.Remote, time.Second)
	m.Skipped(activity.SkipUnchanged)
	local, far := attribute.String("source", "local"), attribute.String("source", "remote")
	rec.Want(2, "snoopy.camera.activity.classifications", attribute.String("activity", "gaming"), local)
	rec.Want(0.5, "snoopy.camera.activity.classifications", attribute.String("activity", "gaming"), far)
	rec.Want(0.5, "snoopy.camera.activity.classifications", attribute.String("activity", "software_development"), far)
	rec.Want(4, "snoopy.camera.activity.classifications")
	rec.Want(1, "snoopy.camera.activity.classifications", attribute.String("activity", "unknown"), local)
	rec.Want(1, "snoopy.camera.activity.inference.duration", local)
	rec.Want(1, "snoopy.camera.activity.inference.duration", far)
	rec.Want(1, "snoopy.camera.activity.skipped", attribute.String("reason", "unchanged"))
}

func TestActivityModes(t *testing.T) {
	for v, want := range map[string]ActivityMode{
		"": ActivityOff, "off": ActivityOff, "0": ActivityOff, "false": ActivityOff, "no": ActivityOff, "No": ActivityOff,
		"local": ActivityLocal, "1": ActivityLocal, "true": ActivityLocal, "yes": ActivityLocal, "T": ActivityLocal,
		"remote": ActivityRemote, "Remote": ActivityRemote,
	} {
		env := map[string]string{"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "hunter2", "SNOOPY_CAMERA_ACTIVITY": v}
		if c, err := ParseConfig(envOf(env), nil, t.Output()); err != nil || c.Activity != want {
			t.Errorf("%q: %q, %v; want %q", v, c.Activity, err, want)
		}
	}
	for arg, want := range map[string]ActivityMode{"-activity": ActivityLocal, "-activity=false": ActivityOff, "-activity=remote": ActivityRemote} {
		if c, err := ParseConfig(envOf(signIn), []string{arg, "-fps", "3"}, t.Output()); err != nil || c.Activity != want || c.FPS != 3 {
			t.Errorf("%s: %+v, %v", arg, c, err)
		}
	}
}

func TestRemoteSettings(t *testing.T) {
	env := func(more map[string]string) func(string) (string, bool) {
		all := map[string]string{"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "hunter2", "SNOOPY_CAMERA_ACTIVITY": "remote"}
		for k, v := range more {
			all["SNOOPY_CAMERA_ACTIVITY_REMOTE_"+k] = v
		}
		return envOf(all)
	}
	c, err := ParseConfig(env(nil), nil, t.Output())
	want := remote.Config{URL: "https://api.anthropic.com", Model: "claude-haiku-5-5", Timeout: 10 * time.Second, Width: 1280, Height: 720}
	if err != nil || c.ActivityRemote != want || c.ActivityRemote.HasCredential() {
		t.Errorf("by default: %+v, %v", c.ActivityRemote, err)
	}
	c, err = ParseConfig(env(map[string]string{
		"URL": "http://gateway.example:8080/x", "MODEL": "m", "TIMEOUT": "3s", "SIZE": "640X360", "CONFIDENCE": "0.5", "KEY": " top-secret ",
	}), nil, t.Output())
	if r := c.ActivityRemote; err != nil || r.Host() != "gateway.example:8080" || r.Model != "m" || r.Timeout != 3*time.Second || r.Width != 640 || r.Height != 360 || *r.Confidence != 0.5 || r.Key != "top-secret" {
		t.Errorf("%+v, %v", r, err)
	}
	for _, bad := range []map[string]string{
		{"URL": "gateway.example"}, {"URL": "ftp://gateway.example"}, {"URL": "https://"}, {"URL": "https://x/?a=b"}, {"URL": "https://x/v1/"},
		{"URL": "https://user:top-secret@x"}, {"URL": "https://user:top-secret%@x"},
		{"TIMEOUT": "0s"}, {"TIMEOUT": "1h"}, {"TIMEOUT": "x"}, {"SIZE": "big"}, {"SIZE": "0x0"}, {"SIZE": "9999x9999"}, {"CONFIDENCE": "2"},
		{"KEY": "top-secret", "AUTH_TOKEN": "top-secret"},
	} {
		if _, err := ParseConfig(env(bad), nil, t.Output()); err == nil || strings.Contains(err.Error(), "top-secret") {
			t.Errorf("%v: %v", bad, err)
		}
	}
	var help bytes.Buffer
	if _, err := ParseConfig(env(map[string]string{"KEY": "top-secret"}), []string{"-help"}, &help); !errors.Is(err, flag.ErrHelp) || strings.Contains(help.String(), "top-secret") {
		t.Errorf("help: %v\n%s", err, help.String())
	}
}

// remotely runs classify in remote mode without a local model.
func remotely(t *testing.T, url, key string, wait func(*telemetrytest.Recorder)) *telemetrytest.Recorder {
	in, rec := watched(t)
	cfg := testConfig(t)
	cfg.Activity, cfg.ActivityModel, cfg.ActivityInterval = ActivityRemote, t.TempDir(), 20*time.Millisecond
	cfg.ActivityRemote.URL, cfg.ActivityRemote.Key = url, key
	var n atomic.Uint64
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		classify(ctx, cfg, func() *activity.Frame { // another picture each time
			m := newCanvas(640, 360)
			fill(m.Y, uint8(n.Add(1)*40)) //nolint:gosec // wraps
			return &activity.Frame{Image: m, Rect: image.Rect(0, 0, 640, 360), ID: n.Load()}
		}, nil, newOnDemand(0), in)
	}()
	wait(rec)
	cancel()
	<-done
	return rec
}

func TestRemoteActivity(t *testing.T) {
	s := remotetest.New(t, remotetest.Activity("gaming"))
	total := func(rec *telemetrytest.Recorder, name string, a ...attribute.KeyValue) float64 {
		v, _ := rec.Value(name, a...)
		return v
	}
	result := func(s string) attribute.KeyValue { return attribute.String("result", s) }
	rec := remotely(t, s.URL, remotetest.Key, func(rec *telemetrytest.Recorder) {
		until(t, "answers", func() bool { return total(rec, "snoopy.camera.activity.remote.requests", result("ok")) >= 2 })
		s.Set(remotetest.Status(429, "slow down"))
		until(t, "the pause", func() bool {
			return total(rec, "snoopy.camera.activity.remote.requests", result("breaker_open")) >= 1
		})
	})
	rec.Want(3, "snoopy.camera.activity.remote.requests", result("rate_limited"))
	ok := total(rec, "snoopy.camera.activity.remote.requests", result("ok"))
	rec.Want(1500*ok, "snoopy.camera.activity.remote.tokens", attribute.String("type", "input"))
	rec.Want(12*ok, "snoopy.camera.activity.remote.tokens", attribute.String("type", "output"))
	rec.Want(ok, "snoopy.camera.activity.classifications", attribute.String("activity", "gaming"), attribute.String("source", "remote"))
	if total(rec, "snoopy.camera.activity.classifications", attribute.String("activity", "unknown"), attribute.String("source", "remote")) < 3 {
		t.Error("failures do not count as unknown")
	}
	if _, used := rec.Value("snoopy.camera.activity.fallbacks"); used {
		t.Error("fell back to a model that is not there")
	}

	// One span for each request, with no word about the picture or the key.
	spans := rec.AllSpans()
	if len(spans) != int(ok)+3 {
		t.Errorf("%d spans for %v requests", len(spans), ok+3)
	}
	for _, sp := range spans {
		r := telemetrytest.Attr(sp, "snoopy.activity.remote.result")
		if sp.Name() != "snoopy.camera.activity.remote" || len(sp.Attributes()) != 2 || r != "ok" && r != "rate_limited" || (sp.Status().Code == codes.Error) != (r != "ok") {
			t.Errorf("span %s %v %v", sp.Name(), sp.Attributes(), sp.Status())
		}
	}
	// The trace goes on in a gateway; the host is in no metric.
	if h := s.Requests()[0].Header; h.Get("Traceparent") == "" || h.Get("Baggage") != "" {
		t.Errorf("headers: %v", h)
	}
	if _, found := rec.Value("http.client.request.duration"); !found {
		t.Error("the requests are not in the HTTP metrics")
	}
	for _, k := range rec.AttributeKeys("http.client.") {
		if strings.HasPrefix(k, "server.") || strings.HasPrefix(k, "url.full") {
			t.Errorf("the HTTP metrics have %s", k)
		}
	}
	for what, n := range map[string]int{
		"no local activity classification to fall back to":            1,
		"PICTURES OF THE WHOLE SCREEN, at most 1280x720, ARE SENT TO": 1,
		"failed 3 times in a row":                                     1,
		"not encrypted":                                               0, // it is this computer
		"gaming":                                                      0,
		remotetest.Key:                                                0,
	} {
		if got := rec.Logs(what); len(got) != n {
			t.Errorf("%q logged %d times, want %d", what, len(got), n)
		}
	}
}

// Two activities on one picture share its 1, and the log does not name them.
func TestRemoteActivityOnASplitScreen(t *testing.T) {
	s := remotetest.New(t, remotetest.Activity("coding", "gaming"))
	const name = "snoopy.camera.activity.classifications"
	rec := remotely(t, s.URL, remotetest.Key, func(rec *telemetrytest.Recorder) {
		until(t, "answers", func() bool { v, _ := rec.Value(name); return v >= 5 })
	})
	n, _ := rec.Value(name)
	source := attribute.String("source", "remote")
	if n != math.Trunc(n) {
		t.Errorf("the pictures add up to %v", n)
	}
	rec.Want(n/2, name, attribute.String("activity", "software_development"), source)
	rec.Want(n/2, name, attribute.String("activity", "gaming"), source)
	if got := slices.Concat(rec.Logs("gaming"), rec.Logs("software_development"), rec.Logs("coding"), rec.Logs("side_by_side")); len(got) != 0 {
		t.Errorf("logged: %+v", got)
	}
	for _, sp := range rec.AllSpans() {
		if len(sp.Attributes()) > 2 { // the result and the status, as in TestRemoteActivity
			t.Errorf("span attributes: %v", sp.Attributes())
		}
	}
}

func TestRemoteActivityNeedsAKey(t *testing.T) {
	s := remotetest.New(t, remotetest.Activity("gaming"))
	rec := remotely(t, s.URL, "", func(rec *telemetrytest.Recorder) {
		until(t, "the warning", func() bool { return len(rec.Logs("activity classification is off: ")) == 1 })
	})
	if got := rec.Logs("there is no key; set SNOOPY_CAMERA_ACTIVITY_REMOTE_KEY"); len(got) != 1 || got[0].Severity != "WARN" {
		t.Errorf("logs: %+v", got)
	}
	if n := len(s.Requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

func TestPlain(t *testing.T) {
	for address, want := range map[string]bool{
		"https://gateway.example": false, "http://gateway.example:8080": true, "http://192.0.2.1": true,
		"http://localhost:1": false, "http://127.0.0.1": false, "http://[::1]:80": false,
	} {
		if plain(address) != want {
			t.Errorf("%s: %v", address, !want)
		}
	}
}
