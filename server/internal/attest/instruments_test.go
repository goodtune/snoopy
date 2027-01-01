package attest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/telemetry/telemetrytest"
)

func TestTelemetryOfEvaluations(t *testing.T) {
	e := newEnv(t)
	e.install()
	rec := telemetrytest.New(t, "attest")
	d := e.deps(&logBuf{})
	d.Telemetry = rec.Telemetry
	d.Now = func() time.Time { return e.now }
	s, err := NewService(e.cfg, "test", d)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.Value("snoopy.attest.state"); ok {
		t.Error("a state before the first evaluation")
	}
	state := func(s State) attribute.KeyValue { return attribute.String("state", string(s)) }
	s.step(context.Background())
	rec.Want(1, "snoopy.attest.state")
	rec.Want(1, "snoopy.attest.state", state(StateRecording))
	if _, ok := rec.Value("snoopy.attest.check.failures"); ok {
		t.Error("failures although everything is fine")
	}

	e.lg.set(func(f *fakeLogind) { f.active.LockedHint = true })
	s.step(context.Background())
	rec.Want(0, "snoopy.attest.state", state(StateRecording))
	rec.Want(1, "snoopy.attest.state", state(StateLocked))

	e.lg.set(func(f *fakeLogind) { f.active = nil })
	s.step(context.Background())
	rec.Want(1, "snoopy.attest.state", state(StateNoSession))
	rec.Want(1, "snoopy.attest.check.failures", attribute.String("check", "session"), attribute.String("reason", ReasonNoActiveSession))
	rec.Want(3, "snoopy.attest.evaluation.duration")

	spans := rec.Spans("snoopy.attest.evaluate")
	if len(spans) != 3 || telemetrytest.Attr(spans[0], "snoopy.attest.state") != "recording" ||
		!strings.Contains(telemetrytest.Attr(spans[2], "snoopy.attest.reasons"), ReasonNoActiveSession) {
		t.Errorf("spans = %v", spans)
	}
	logs := rec.Logs("state ")
	if len(logs) != 3 || logs[0].Attrs["session"] != "2" || logs[2].Attrs["state"] != "no_session" || logs[0].TraceID == "" {
		t.Errorf("logs = %+v", logs)
	}
	for _, l := range rec.Logs("") {
		if slices.ContainsFunc([]string{e.root, e.home}, func(p string) bool { return strings.Contains(l.Body, p) }) {
			t.Errorf("path in %q", l.Body)
		}
	}
}
