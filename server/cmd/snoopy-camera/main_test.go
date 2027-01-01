package main

import (
	"bytes"
	"runtime/debug"
	"testing"

	"snoopy/internal/telemetry/telemetrytest"
)

// With telemetry, stderr has why the camera ended, and next to nothing else.
func TestFatalErrorIsLoggedTwice(t *testing.T) {
	c := telemetrytest.NewLogReceiver(t)
	t.Setenv("PATH", t.TempDir())
	env := map[string]string{"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "test-password"}
	var out, errOut bytes.Buffer
	rc := realMain([]string{"-addr", "127.0.0.1"}, func(k string) (string, bool) { v, ok := env[k]; return v, ok }, &out, &errOut)
	if rc != 1 {
		t.Errorf("rc = %d", rc)
	}
	c.WantFatal(t, errOut.String(), " starting", "ffmpeg")
}

func TestVersionFrom(t *testing.T) {
	const (
		rev    = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d"
		pseudo = "v0.0.0-20270305160211-1a2b3c4d5e6f"
	)
	info := func(module string, settings ...string) *debug.BuildInfo {
		bi := &debug.BuildInfo{Main: debug.Module{Version: module}}
		for i := 0; i < len(settings); i += 2 {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: settings[i], Value: settings[i+1]})
		}
		return bi
	}
	for name, c := range map[string]struct {
		stamped string
		bi      *debug.BuildInfo
		want    string
	}{
		"release":                {"0.6.0", info(pseudo, "vcs.revision", rev, "vcs.modified", "true"), "0.6.0"},
		"installed release":      {"dev", info("v0.6.0"), "0.6.0"},
		"installed revision":     {"dev", info(pseudo), pseudo[1:]},
		"checkout":               {"dev", info(pseudo, "vcs.revision", rev, "vcs.modified", "false"), "dev-1a2b3c4d5e6f"},
		"changed checkout":       {"dev", info(pseudo+"+dirty", "vcs.revision", rev, "vcs.modified", "true"), "dev-1a2b3c4d5e6f-dirty"},
		"checkout, no version":   {"dev", info("(devel)", "vcs.revision", rev), "dev-1a2b3c4d5e6f"},
		"short revision":         {"dev", info("", "vcs.revision", "1a2b"), "dev-1a2b"},
		"no version control":     {"dev", info("(devel)", "GOOS", "linux"), "dev"},
		"no build info whatever": {"dev", nil, "dev"},
	} {
		if got := versionFrom(c.stamped, c.bi); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
