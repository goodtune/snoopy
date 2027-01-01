package main

import (
	"errors"
	"testing"
	"time"
)

// slowShell makes both clients wait for answer before each start, and checks
// at the end of the test that there was never more than one request.
func slowShell(t *testing.T, a, b *fakeScreencaster) (answer func(error)) {
	t.Helper()
	hold := make(chan error)
	a.hold, b.hold = hold, hold
	t.Cleanup(func() {
		for _, f := range []*fakeScreencaster{a, b} {
			_ = f.Reconnect() // the process ends
			f.mu.Lock()
			if f.maxWait > 1 {
				t.Errorf("%s: %d requests at once", f.name, f.maxWait)
			}
			if f.misused {
				t.Errorf("%s: Stop while a start was pending", f.name)
			}
			f.mu.Unlock()
		}
	})
	return func(err error) {
		t.Helper()
		select {
		case hold <- err:
		case <-time.After(5 * time.Second):
			t.Fatal("no request to answer")
		}
	}
}

func attempts(fs ...*fakeScreencaster) int {
	n := 0
	for _, f := range fs {
		n += f.startAttempts()
	}
	return n
}

// still checks that cond holds for a while.
func still(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 15 {
		if !cond() {
			t.Fatalf("no longer true: %s", what)
		}
		time.Sleep(4 * time.Millisecond)
	}
}

// A process that exits leaves its request behind in GNOME Shell's queue and
// adds another, until systemd's start limit ends it.
func TestRecordLoopFirstStartFailsAndIsRetried(t *testing.T) {
	logs := captureLog(t)
	a, b, _ := newFakePair()
	notReady := errors.New("not ready")
	a.setStartErr(notReady)
	b.setStartErr(notReady)
	const segment = 300 * time.Millisecond
	stop := runLoop(t, loopConfig{segment: segment, healthCheck: 5 * time.Millisecond, retryDelay: time.Millisecond, retryMax: 4 * time.Millisecond}, a, b)
	waitFor(t, time.Second, "attempts on both clients", func() bool { return a.startAttempts() >= 3 && b.startAttempts() >= 3 })
	a.setStartErr(nil)
	b.setStartErr(nil)
	waitFor(t, time.Second, "recording", func() bool { return recordingCount(a, b) == 1 })
	time.Sleep(segment / 2)
	if n := totalStarts(a, b); n != 1 {
		t.Fatalf("%d starts half a segment later, want 1", n)
	}
	waitFor(t, 2*time.Second, "the next segment", func() bool { return totalStarts(a, b) == 2 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := logs.count("Start screencast failed"); n != 1 {
		t.Errorf("%d failure lines, want 1", n)
	}
	if n := logs.count("after the first failure"); n != 1 {
		t.Errorf("%d recovery lines, want 1", n)
	}
}

// An answer that comes after the timeout is the start, and nothing else was
// asked for meanwhile, whatever happened.
func TestRecordLoopAdoptsLateStart(t *testing.T) {
	logs := captureLog(t)
	a, b, _ := newFakePair()
	answer := slowShell(t, a, b)
	ev := newFakeEvents(false)
	const segment = 300 * time.Millisecond
	stop := runLoop(t, loopConfig{
		segment: segment, healthCheck: 5 * time.Millisecond, retryDelay: time.Millisecond, recoverDelay: time.Millisecond,
		startTimeout: 10 * time.Millisecond, giveUp: time.Hour, stallTimeout: time.Millisecond, events: ev,
	}, a, b)
	waitFor(t, time.Second, "the timeout", func() bool { return logs.count("has not answered") == 1 })
	for _, e := range []sessionEvent{evResumed, evScreencastError, evUnlocked} {
		ev.ch <- e
	}
	still(t, "one request only", func() bool { return attempts(a, b) == 1 })
	answer(nil)
	waitFor(t, time.Second, "recording", func() bool { return recordingCount(a) == 1 })
	if n := logs.count("after the first failure: a.webm"); n != 1 {
		t.Errorf("%d recovery lines, want 1", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := recordingCount(a, b); n != 0 {
		t.Errorf("%d recordings left", n)
	}
}

// The segment timer starts when the recording does.
func TestRecordLoopLateStartArmsSegmentTimer(t *testing.T) {
	a, b, _ := newFakePair()
	answer := slowShell(t, a, b)
	const segment = 200 * time.Millisecond
	stop := runLoop(t, loopConfig{segment: segment, healthCheck: time.Hour}, a, b)
	waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
	still(t, "one request", func() bool { return attempts(a, b) == 1 })
	answer(nil)
	began := time.Now()
	waitFor(t, 2*time.Second, "the next segment's request", func() bool { return attempts(b) == 1 })
	if d := time.Since(began); d < segment*3/4 {
		t.Errorf("next segment after %s, want %s", d, segment)
	}
	// The current segment goes on until the next one has started.
	still(t, "the first recording goes on", func() bool { _, stops, rec := a.counts(); return rec && stops == 0 })
	answer(nil)
	waitFor(t, time.Second, "the switch", func() bool { return recordingCount(a) == 0 && recordingCount(b) == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// A request that is never answered is dropped with its connection.
func TestRecordLoopGivesUpOnARequest(t *testing.T) {
	a, b, _ := newFakePair()
	answer := slowShell(t, a, b)
	stop := runLoop(t, loopConfig{
		segment: time.Hour, healthCheck: time.Hour, retryDelay: time.Millisecond,
		startTimeout: 10 * time.Millisecond, giveUp: 30 * time.Millisecond,
	}, a, b)
	waitFor(t, time.Second, "a second request", func() bool { return attempts(a, b) == 2 })
	a.mu.Lock()
	reconns := a.reconns
	a.mu.Unlock()
	if reconns != 1 {
		t.Errorf("reconnected %d times before the second request, want 1", reconns)
	}
	answer(nil)
	waitFor(t, time.Second, "recording", func() bool { return recordingCount(a, b) == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordLoopLockDuringPendingStart(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		logs := captureLog(t)
		a, b, _ := newFakePair()
		answer := slowShell(t, a, b)
		ev := newFakeEvents(false)
		stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, retryDelay: time.Millisecond, events: ev}, a, b)
		waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
		ev.ch <- evLocked
		waitFor(t, time.Second, "the lock", func() bool { return logs.count("Session locked") == 1 })
		answer(errors.New("Session closed unexpectedly"))
		still(t, "no request while locked", func() bool { return attempts(a, b) == 1 })
		ev.ch <- evUnlocked
		answer(nil)
		waitFor(t, time.Second, "recording", func() bool { return recordingCount(a, b) == 1 })
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		if n := logs.count("Start screencast failed"); n != 0 {
			t.Errorf("%d failure lines for a lock", n)
		}
	})
	t.Run("started, then killed", func(t *testing.T) {
		a, b, _ := newFakePair()
		answer := slowShell(t, a, b)
		ev := newFakeEvents(false)
		stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, events: ev}, a, b)
		waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
		ev.ch <- evLocked
		answer(nil)
		waitFor(t, time.Second, "the start", func() bool { return recordingCount(a) == 1 })
		a.kill()
		ev.ch <- evScreencastError
		waitFor(t, time.Second, "the dead client stopped", func() bool { _, stops, _ := a.counts(); return stops == 1 })
		ev.ch <- evUnlocked
		answer(nil)
		waitFor(t, time.Second, "recording", func() bool { return recordingCount(a, b) == 1 })
		if err := stop(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unlocked before the answer", func(t *testing.T) {
		a, b, _ := newFakePair()
		answer := slowShell(t, a, b)
		ev := newFakeEvents(false)
		stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, retryDelay: time.Hour, recoverDelay: time.Millisecond, events: ev}, a, b)
		waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
		ev.ch <- evLocked
		ev.ch <- evUnlocked
		still(t, "one request", func() bool { return attempts(a, b) == 1 })
		answer(errors.New("Session closed unexpectedly"))
		answer(nil) // asked again at once, not after retryDelay
		waitFor(t, time.Second, "recording", func() bool { return recordingCount(a, b) == 1 })
		if err := stop(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRecordLoopShutdownDuringPendingStart(t *testing.T) {
	a, b, _ := newFakePair()
	slowShell(t, a, b)
	stop := runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour}, a, b)
	waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
	begin := time.Now()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 500*time.Millisecond {
		t.Errorf("shutdown took %s", d)
	}
}

func TestRecordLoopConnectionLostDuringPendingStart(t *testing.T) {
	a, b, _ := newFakePair()
	slowShell(t, a, b)
	done := make(chan error, 1)
	go func() {
		done <- recordLoop(t.Context(), loopConfig{segment: time.Hour, healthCheck: time.Hour}, a, b)
	}()
	waitFor(t, time.Second, "the request", func() bool { return attempts(a) == 1 })
	a.setPingErr(errors.New("bus gone"))
	_ = a.Reconnect() // ends the call
	select {
	case err := <-done:
		if !errors.Is(err, errConnectionLost) {
			t.Fatalf("err = %v, want errConnectionLost", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recordLoop did not return")
	}
}
