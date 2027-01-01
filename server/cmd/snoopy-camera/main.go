// Command snoopy-camera presents this desktop's screen to a video recorder
// (such as UniFi Protect) as an ONVIF network camera, using the pictures the
// snoopy recorder takes. See docs/camera.md.
//
// "snoopy-camera fetch-model", "import-model" and "activity-test" are for the
// administrator, about the model of the activity classification.
//
// Exit status: 0 on SIGINT/SIGTERM or -help/-version, 1 on runtime errors
// (no ffmpeg, a port that cannot be bound), 2 on invalid flags or
// SNOOPY_CAMERA_* values, including a missing user name or password.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"snoopy/internal/camera"
	"snoopy/internal/telemetry"
)

// Build metadata, set at link time by GoReleaser via -X main.version=... etc.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func buildVersion() string {
	bi, _ := debug.ReadBuildInfo()
	return versionFrom(version, bi)
}

// versionFrom returns the version stamped at link time, or "dev-" and the
// revision for a build from a git checkout, or the module version recorded by
// `go install`, or "dev". The revision comes before the module version because
// go build also makes up a module version for a checkout. bi may be nil.
func versionFrom(stamped string, bi *debug.BuildInfo) string {
	if stamped != "dev" || bi == nil {
		return stamped
	}
	var rev, dirty string
	for _, s := range bi.Settings {
		switch {
		case s.Key == "vcs.revision":
			rev = s.Value[:min(12, len(s.Value))]
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "-dirty"
		}
	}
	if rev != "" {
		return "dev-" + rev + dirty
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return strings.TrimPrefix(v, "v")
	}
	return stamped
}

func main() {
	os.Exit(realMain(os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr))
}

func realMain(args []string, lookupEnv func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) > 0 {
		if command := newModelCommands(lookupEnv, stdout, stderr).find(args[0]); command != nil {
			return command(args[1:])
		}
	}
	cfg, err := camera.ParseConfig(lookupEnv, args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stderr, modelUsage)
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "snoopy-camera: %v\n", err)
		return 2
	}
	if cfg.ShowVersion {
		_, _ = fmt.Fprintf(stdout, "snoopy-camera %s (commit %s, built %s)\n", buildVersion(), commit, date)
		return 0
	}

	tel, stopTelemetry := telemetry.Setup(context.Background(), telemetry.Options{
		Component: "camera", Version: buildVersion(),
		Local: func(line string) { _, _ = fmt.Fprintln(stderr, line) },
	})
	defer stopTelemetry()
	defer tel.CaptureStdLog()()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tel.Log.Info(fmt.Sprintf("snoopy-camera %s starting", buildVersion()))
	if err := camera.Run(ctx, cfg, camera.Options{Version: buildVersion(), Telemetry: tel}); err != nil {
		tel.Log.Error(fmt.Sprintf("snoopy-camera: %v", err), telemetry.AlsoLocal)
		return 1
	}
	tel.Log.Info("snoopy-camera stopped")
	return 0
}
