package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeScreencaster records calls and simulates GNOME Shell's rule that a
// client may only have one recording at a time.
type fakeScreencaster struct {
	mu        sync.Mutex
	name      string
	file      string // what Start returns; name.webm if empty
	recording bool
	starts    int // successful starts
	attempts  int // all Start calls
	stops     int
	startErr  error
	pingErr   error
	hold      chan error // if set, Start waits here for the shell's answer
	gone      chan struct{}
	waiting   int // Start calls not answered yet
	maxWait   int
	misused   bool // Stop while a start was pending
	reconns   int
	log       *[]string
	logMu     *sync.Mutex
}

func (f *fakeScreencaster) event(s string) {
	f.logMu.Lock()
	*f.log = append(*f.log, f.name+":"+s)
	f.logMu.Unlock()
}

func (f *fakeScreencaster) Start(string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.waiting++
	f.maxWait = max(f.maxWait, f.waiting)
	defer func() { f.waiting-- }()
	if hold, gone := f.hold, f.gone; hold != nil {
		var err error
		f.mu.Unlock()
		select {
		case err = <-hold:
		case <-gone:
			err = dbus.ErrClosed
		}
		f.mu.Lock()
		if err != nil {
			return "", err
		}
	}
	if f.startErr != nil {
		return "", f.startErr
	}
	if f.recording {
		return "", errors.New("already recording")
	}
	f.recording = true
	f.starts++
	f.event("start")
	if f.file != "" {
		return f.file, nil
	}
	return f.name + ".webm", nil
}

func (f *fakeScreencaster) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.misused = f.misused || f.waiting > 0
	f.stops++
	f.recording = false
	f.event("stop")
	return nil
}

// Reconnect drops a waiting Start and the recording, as GNOME Shell does when
// the client vanishes.
func (f *fakeScreencaster) Reconnect() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconns++
	f.recording = false
	close(f.gone)
	f.gone = make(chan struct{})
	return nil
}

func (f *fakeScreencaster) Ping() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pingErr
}

func (f *fakeScreencaster) setPingErr(err error) {
	f.mu.Lock()
	f.pingErr = err
	f.mu.Unlock()
}

func (f *fakeScreencaster) setStartErr(err error) {
	f.mu.Lock()
	f.startErr = err
	f.mu.Unlock()
}

// kill ends the recording the way GNOME Shell does on lock: no Stop call.
func (f *fakeScreencaster) kill() {
	f.mu.Lock()
	f.recording = false
	f.event("killed")
	f.mu.Unlock()
}

func (f *fakeScreencaster) startAttempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

func (f *fakeScreencaster) counts() (starts, stops int, recording bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.stops, f.recording
}

func newFakePair() (a, b *fakeScreencaster, events func() []string) {
	var (
		log []string
		mu  sync.Mutex
	)
	a = &fakeScreencaster{name: "a", log: &log, logMu: &mu, gone: make(chan struct{})}
	b = &fakeScreencaster{name: "b", log: &log, logMu: &mu, gone: make(chan struct{})}
	return a, b, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), log...)
	}
}

// TestRecordLoopRotatesDespiteHealthChecks guards against the segment timer
// being re-armed by every health-check tick: with health checks firing much
// more often than the segment length, segments must still rotate.
func TestRecordLoopRotatesDespiteHealthChecks(t *testing.T) {
	a, b, events := newFakePair()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	err := recordLoop(ctx, loopConfig{
		segment:     60 * time.Millisecond,
		healthCheck: 5 * time.Millisecond,
		retryDelay:  10 * time.Millisecond,
	}, a, b)
	if err != nil {
		t.Fatalf("recordLoop returned %v, want nil on cancel", err)
	}

	ev := events()
	starts := 0
	for _, e := range ev {
		if strings.HasSuffix(e, ":start") {
			starts++
		}
	}
	if starts < 4 { // initial + at least 3 rotations in ~400ms with 60ms segments
		t.Fatalf("expected at least 4 starts (segments rotating), got %d: %v", starts, ev)
	}

	// Overlap: each rotation starts the other client before stopping the current one.
	if ev[0] != "a:start" || ev[1] != "b:start" || ev[2] != "a:stop" || ev[3] != "a:start" || ev[4] != "b:stop" {
		t.Errorf("unexpected rotation order: %v", ev)
	}

	// Cleanup: nothing left recording after return.
	for _, f := range []*fakeScreencaster{a, b} {
		if _, _, rec := f.counts(); rec {
			t.Errorf("%s still recording after recordLoop returned", f.name)
		}
	}
}

func TestRecordLoopConnectionLost(t *testing.T) {
	a, b, _ := newFakePair()
	go func() {
		time.Sleep(30 * time.Millisecond)
		b.setPingErr(errors.New("bus gone"))
	}()

	done := make(chan error, 1)
	go func() {
		done <- recordLoop(context.Background(), loopConfig{
			segment:     time.Hour,
			healthCheck: 5 * time.Millisecond,
			retryDelay:  time.Millisecond,
		}, a, b)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, errConnectionLost) {
			t.Fatalf("err = %v, want errConnectionLost", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("recordLoop did not exit on lost connection")
	}
	if _, stops, rec := a.counts(); rec || stops != 1 {
		t.Errorf("active recording must be stopped before exit: stops=%d recording=%v", stops, rec)
	}
}

func TestRecordLoopFallsBackToStopThenStart(t *testing.T) {
	a, b, events := newFakePair()
	b.setStartErr(errors.New("nope"))
	stop := runLoop(t, loopConfig{segment: 50 * time.Millisecond, healthCheck: time.Hour}, a, b)
	waitFor(t, time.Second, "restart on the same client", func() bool { return totalStarts(a) >= 2 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if ev := strings.Join(events(), ","); !strings.HasPrefix(ev, "a:start,a:stop,a:start") {
		t.Errorf("events = %s", ev)
	}
}

func TestRecordLoopRecoversAfterFailedRotation(t *testing.T) {
	a, b, _ := newFakePair()
	b.setStartErr(errors.New("b broken"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- recordLoop(ctx, loopConfig{
			segment:     20 * time.Millisecond,
			healthCheck: time.Hour,
			retryDelay:  5 * time.Millisecond,
		}, a, b)
	}()

	// Make a's restart fail once mid-rotation, then recover.
	time.Sleep(10 * time.Millisecond)
	a.setStartErr(errors.New("transient"))
	time.Sleep(40 * time.Millisecond)
	a.setStartErr(nil)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, _, rec := a.counts(); rec {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recording was not restarted after transient failure")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("recordLoop returned %v", err)
	}
}

func TestBuildVersion(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })

	version = "0.1.0"
	if got := buildVersion(); got != "0.1.0" {
		t.Errorf("buildVersion() = %q, want ldflags value 0.1.0", got)
	}
	version = "dev"
	if got := buildVersion(); got == "" {
		t.Error("buildVersion() returned empty string")
	}
}

func TestEnvName(t *testing.T) {
	for name, want := range map[string]string{
		"out":             "SNOOPY_OUT",
		"health-check":    "SNOOPY_HEALTH_CHECK",
		"keep-recordings": "SNOOPY_KEEP_RECORDINGS",
	} {
		if got := envName(name); got != want {
			t.Errorf("envName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestEnvDefaults(t *testing.T) {
	vars := map[string]string{
		"SNOOPY_CAMERA_SOCKET":   " none ",
		"SNOOPY_SEGMENT":         "5m",
		"SNOOPY_TEMPLATE":        "", // empty counts as unset
		"SNOOPY_HEALTH_CHECK":    "soon",
		"SNOOPY_KEEP_RECORDINGS": "some",
	}
	lookup := func(k string) (string, bool) { v, ok := vars[k]; return v, ok }

	t.Run("valid and unset", func(t *testing.T) {
		env := newEnvDefaults(lookup)
		if got := env.string("camera-socket", "/run/s"); got != "none" {
			t.Errorf("camera-socket = %q, want none", got)
		}
		if got := env.string("template", "screen-%d-%t.webm"); got != "screen-%d-%t.webm" {
			t.Errorf("template = %q, want built-in default", got)
		}
		if got := env.string("out", ""); got != "" {
			t.Errorf("out = %q, want empty", got)
		}
		if got := env.duration("segment", 30*time.Minute); got != 5*time.Minute {
			t.Errorf("segment = %s, want 5m", got)
		}
		if got := env.duration("pause", time.Second); got != time.Second {
			t.Errorf("pause = %s, want 1s", got)
		}
		if err := env.err(); err != nil {
			t.Errorf("err() = %v, want nil", err)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		env := newEnvDefaults(lookup)
		if got := env.duration("health-check", 5*time.Second); got != 5*time.Second {
			t.Errorf("health-check = %s, want fallback 5s", got)
		}
		if !env.bool("keep-recordings", true) {
			t.Error("keep-recordings = false, want fallback true")
		}
		err := env.err()
		if err == nil {
			t.Fatal("err() = nil, want parse errors")
		}
		for _, want := range []string{`SNOOPY_HEALTH_CHECK="soon"`, `SNOOPY_KEEP_RECORDINGS="some"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err() = %q, want it to mention %s", err, want)
			}
		}
	})
}
