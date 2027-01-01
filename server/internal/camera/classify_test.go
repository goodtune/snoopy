package camera

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/camera/activity"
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
	m.Classified(activity.Gaming, activity.Local)
	m.Classified(activity.Gaming, activity.Local)
	m.Classified(activity.Unknown, activity.Local)
	m.Inferred(activity.Local, 50 * time.Millisecond)
	m.Skipped(activity.SkipUnchanged)
	rec.Want(2, "snoopy.camera.activity.classifications", attribute.String("activity", "gaming"), attribute.String("source", "local"))
	rec.Want(1, "snoopy.camera.activity.classifications", attribute.String("activity", "unknown"), attribute.String("source", "local"))
	rec.Want(1, "snoopy.camera.activity.inference.duration", attribute.String("source", "local"))
	rec.Want(1, "snoopy.camera.activity.skipped", attribute.String("reason", "unchanged"))
}
