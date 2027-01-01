package camera

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/camera/activity"
)

func TestClassifyWithoutAModel(t *testing.T) {
	in, rec := watched(t)
	cfg := testConfig(t)
	cfg.ActivityModel = t.TempDir()
	// It returns by itself, and the camera goes on.
	classify(t.Context(), cfg, func() *activity.Frame { t.Error("sampled"); return nil }, in)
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
	m.Classified(activity.Gaming)
	m.Classified(activity.Gaming)
	m.Classified(activity.Unknown)
	m.Inferred(50 * time.Millisecond)
	m.Skipped(activity.SkipUnchanged)
	rec.Want(2, "snoopy.camera.activity.classifications", attribute.String("activity", "gaming"))
	rec.Want(1, "snoopy.camera.activity.classifications", attribute.String("activity", "unknown"))
	rec.Want(1, "snoopy.camera.activity.inference.duration")
	rec.Want(1, "snoopy.camera.activity.skipped", attribute.String("reason", "unchanged"))
}
