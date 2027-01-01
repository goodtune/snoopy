package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"

	"snoopy/internal/camera/frames"
	"snoopy/internal/telemetry"
)

const (
	dest        = "org.gnome.Shell.Screencast"
	objPath     = "/org/gnome/Shell/Screencast"
	iface       = "org.gnome.Shell.Screencast"
	startMethod = iface + ".Screencast"
	stopMethod  = iface + ".StopScreencast"
)

// Build metadata, set at link time by GoReleaser via -X main.version=... etc.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// buildVersion returns the version stamped at link time, falling back to the
// module version recorded by `go install` when built without ldflags.
func buildVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return strings.TrimPrefix(v, "v")
		}
	}
	return version
}

// checkDBusConnection verifies that the DBus connection is still alive
// by calling the Ping method on the Peer interface
func checkDBusConnection(conn *dbus.Conn) error {
	// Use the Peer.Ping method which is available on all DBus connections
	// This is a standard DBus interface for checking connection health
	obj := conn.BusObject()
	call := obj.Call("org.freedesktop.DBus.Peer.Ping", 0)
	if call.Err != nil {
		return fmt.Errorf("DBus connection lost: %w", call.Err)
	}
	return nil
}

func main() {
	os.Exit(realMain())
}

// realMain resolves the configuration, runs the service and returns the
// process exit code. Keeping os.Exit out of run lets deferred cleanup
// (stopping the screencast, closing DBus connections) always execute. It returns 0 without running anything in a
// display-manager greeter session or with only text sessions (see
// notRecordableSession).
func realMain() int {
	res, err := resolveConfig(loadManagedFile(managedConfigPath), os.LookupEnv, os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		stderrLog.Print(err)
		return 2
	}
	if res.showVersion {
		fmt.Printf("snoopy %s (commit %s, built %s)\n", buildVersion(), commit, date)
		return 0
	}
	if res.managed {
		res.ignored = append(res.ignored, useManagedEnv(res.telemetry)...)
	}
	in, stopTelemetry := startTelemetry()
	defer stopTelemetry() // on every way out from here; it takes a moment at most
	for _, w := range res.warnings {
		in.log.Warn("WARNING: "+w, telemetry.AlsoLocal)
	}
	if res.managed {
		in.log.Info(fmt.Sprintf("Managed mode: configuration from %s only (environment and flags ignored)", managedConfigPath), telemetry.AlsoLocal)
		if len(res.ignored) > 0 {
			in.log.Warn("Managed mode: ignored user-supplied settings: "+strings.Join(res.ignored, ", "), telemetry.AlsoLocal)
		}
	}

	// A display manager's login screen runs its own user manager, which also
	// starts a globally enabled unit, and the unit can be started explicitly
	// for a user who has only text sessions (#22). Exit 0 there (before
	// recording starts) so Restart=on-failure leaves the unit
	// inactive.
	if reason := notRecordableSession(in.log); reason != "" {
		in.log.Info(reason)
		return 0
	}

	err = run(res.opts, in)
	if err != nil {
		in.log.Error("ERROR: "+err.Error(), telemetry.AlsoLocal)
		if errors.Is(err, errConnectionLost) {
			in.log.Error("Exiting with error code 1 for systemd restart", telemetry.AlsoLocal)
		}
		return 1
	}
	return 0
}

type options struct {
	outDir         string
	segment        time.Duration
	pause          time.Duration
	fileTemplate   string
	healthCheck    time.Duration
	stallTimeout   time.Duration
	cameraSocket   string // snoopy-camera's socket, "" to send nothing
	keepRecordings bool   // also when snoopy-camera has saved them
}

// run connects to the user's session and records it until SIGINT or SIGTERM.
//
// A recorder runs for every logged-in user, so nothing it does may need
// something they would have to share: it listens on no port and no socket, and
// writes only to its own user's directory. What has to exist once per machine
// belongs to a host service such as snoopy-camera.
func run(o options, in *instruments) error {
	in.log.Info(fmt.Sprintf("snoopy %s starting", buildVersion()))

	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	// Connect to the *session* bus (this must run in the logged-in user
	// session). GNOME Shell allows one recording per DBus client, so two
	// independent connections are used and alternated between: the next
	// segment is started on the idle connection before the current one is
	// stopped, giving overlapping coverage with no gap.
	// Closing a connection also cancels a start that is still pending on it.
	clientA, err := newDBusScreencaster()
	if err != nil {
		return fmt.Errorf("ConnectSessionBus: %w", err)
	}
	defer func() { _ = clientA.Close() }()
	clientB, err := newDBusScreencaster()
	if err != nil {
		return fmt.Errorf("ConnectSessionBus (second connection): %w", err)
	}
	defer func() { _ = clientB.Close() }()

	// Lock/unlock, resume and screencast-error notifications let recording
	// resume as soon as the shell allows it. Without them the loop still
	// recovers through stall detection and the segment timer.
	var events sessionEvents
	if ev, err := newDBusSessionEvents(ctx, in.log); err != nil {
		in.log.Warn(fmt.Sprintf("Warning: session events unavailable, relying on stall detection: %v", err))
	} else {
		events = ev
	}

	if err := record(ctx, o, in, events, clientA, clientB); err != nil {
		return err
	}
	in.log.Info("Shutdown complete")
	return nil
}

// record records through a and b until ctx is done, and meanwhile offers the
// live picture to snoopy-camera.
func record(ctx context.Context, o options, in *instruments, events sessionEvents, a, b screencaster) error {
	home, homeErr := os.UserHomeDir()
	if o.outDir == "" {
		if homeErr != nil {
			return fmt.Errorf("UserHomeDir: %w", homeErr)
		}
		o.outDir = filepath.Join(home, ".cache", "snoopy", "video")
	}
	if err := os.MkdirAll(o.outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", o.outDir, err)
	}

	ctx, cancel := context.WithCancel(ctx)
	var (
		helpers sync.WaitGroup
		// Recordings that snoopy-camera has saved, if they are not to be kept.
		saved savedLog
		// Whether the session is locked, as the recording loop sees it.
		locked atomic.Bool
		// The file it is writing. The live view shows nothing else.
		recording currentRecording
	)
	if !o.keepRecordings && o.cameraSocket != "" {
		c := &cleaner{dir: o.outDir, covers: saved.Covers, log: in.log}
		c.sweep(time.Now(), false) // what is there already is not ours to delete
		helpers.Go(func() { c.Run(ctx, 5*time.Second) })
		defer func() { c.sweep(time.Now(), true) }() // after the helpers have ended
	}
	defer func() { cancel(); helpers.Wait() }()
	if homeErr == nil {
		helpers.Go(func() { removeOldPictures(ctx, oldPicturesDir(home), o.outDir, in.log) })
	}

	// The recording is decoded only for snoopy-camera.
	if o.cameraSocket == "" {
		in.log.Info(fmt.Sprintf("Recording only: no live picture, because %s is none", envName("camera-socket")))
	} else if ffmpeg, err := exec.LookPath("ffmpeg"); err != nil {
		in.log.Warn("Warning: ffmpeg not found in PATH: recording, but snoopy-camera gets no live picture. Install ffmpeg to change that")
	} else {
		helpers.Go(func() {
			feedCamera(ctx, in, ffmpeg, o.cameraSocket, recording.Path, locked.Load, func() { saved.Mark(time.Now()) })
		})
	}

	in.log.Info(fmt.Sprintf("Starting screencast loop: segment=%s", o.segment),
		telemetry.LocalText("Starting screencast loop: out=%s segment=%s", o.outDir, o.segment))
	in.log.Info(fmt.Sprintf("DBus health check enabled: interval=%s", o.healthCheck))
	if o.stallTimeout > 0 {
		in.log.Info(fmt.Sprintf("Stall detection enabled: timeout=%s", o.stallTimeout))
	}
	return recordLoop(ctx, loopConfig{
		template:     filepath.Join(o.outDir, o.fileTemplate),
		segment:      o.segment,
		pause:        o.pause,
		healthCheck:  o.healthCheck,
		retryDelay:   startRetryMin,
		retryMax:     startRetryMax,
		stallTimeout: o.stallTimeout,
		events:       events,
		onLocked:     locked.Store,
		onRecording:  recording.Set,
		in:           in,
	}, a, b)
}

// feedCamera decodes the recording in progress and sends its newest picture
// to snoopy-camera until ctx is done.
func feedCamera(ctx context.Context, in *instruments, ffmpeg, socket string, recording func() string, locked func() bool, onSaved func()) {
	follower := &frameFollower{
		ffmpeg: ffmpeg, every: time.Second, poll: time.Second,
		in: in, current: recording,
	}
	feed := &feedState{lastFrame: follower.LastFrame}
	in.feed.Store(feed)
	sender := frames.Sender{
		Socket: socket, Latest: follower.Latest,
		Every: 500 * time.Millisecond, Retry: 5 * time.Second, Log: in.log, OnSaved: onSaved,
		OnConnected: feed.connected.Store,
	}
	monitor := &staleMonitor{
		after:   staleAfter,
		frame:   follower.LastFrame,
		current: recording,
		stat:    os.Stat, locked: locked, log: in.log,
		onStale: feed.stale.Store,
	}
	var wg sync.WaitGroup
	wg.Go(func() { follower.Run(ctx) })
	wg.Go(func() { sender.Run(ctx) })
	wg.Go(func() { monitor.run(ctx, staleCheckEvery) })
	wg.Wait()
}
