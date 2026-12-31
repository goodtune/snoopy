package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// staleRig drives a staleMonitor with a fake clock, file and follower.
type staleRig struct {
	m      *staleMonitor
	now    time.Time
	seq    uint64
	at     time.Time
	path   string
	size   int64
	locked bool
	log    []string
}

func newStaleRig() *staleRig {
	r := &staleRig{now: time.Unix(1_000_000, 0), path: "a.mp4", size: 1}
	r.m = &staleMonitor{
		after:  time.Minute,
		frame:  func() (uint64, time.Time) { return r.seq, r.at },
		newest: func() (string, error) { return r.path, nil },
		stat:   func(string) (os.FileInfo, error) { return fakeInfo{size: r.size}, nil },
		locked: func() bool { return r.locked },
		logf:   func(f string, a ...any) { r.log = append(r.log, fmt.Sprintf(f, a...)) },
	}
	return r
}

// pass advances the clock in 5 s steps, checking after each.
func (r *staleRig) pass(d time.Duration, frames, growing bool) {
	for end := r.now.Add(d); r.now.Before(end); {
		r.now = r.now.Add(5 * time.Second)
		if growing {
			r.size += 1000
		}
		if frames {
			r.seq++
			r.at = r.now
		}
		r.m.check(r.now)
	}
}

func (r *staleRig) expect(t *testing.T, want ...string) {
	t.Helper()
	if len(r.log) != len(want) {
		t.Fatalf("log = %q, want %d lines", r.log, len(want))
	}
	for i, w := range want {
		if !strings.Contains(r.log[i], w) {
			t.Errorf("line %d = %q, want %q in it", i, r.log[i], w)
		}
	}
}

func TestStaleMonitorWarnsOncePerSpell(t *testing.T) {
	r := newStaleRig()
	r.pass(5*time.Minute, true, true)
	r.expect(t)
	r.pass(50*time.Second, false, true)
	r.expect(t)
	r.pass(10*time.Minute, false, true)
	r.expect(t, "no new frame for 1m5s")
	r.pass(10*time.Second, true, true)
	r.expect(t, "stale", "new frames again after 10m55s")
	r.pass(5*time.Minute, false, true)
	r.pass(5*time.Second, true, true)
	r.expect(t, "stale", "again", "stale", "again after 5m5s")
}

func TestStaleMonitorNoFrameEver(t *testing.T) {
	r := newStaleRig()
	r.pass(2*time.Minute, false, true)
	r.expect(t, "no new frame for")
	r.pass(5*time.Second, true, true)
	r.expect(t, "stale", "again after 2m0s")
}

func TestStaleMonitorQuietCases(t *testing.T) {
	t.Run("file not growing", func(t *testing.T) {
		r := newStaleRig()
		r.pass(time.Minute, true, true)
		r.pass(time.Hour, false, false)
		r.expect(t)
	})
	t.Run("buffered file grows now and then", func(t *testing.T) {
		r := newStaleRig()
		r.pass(time.Minute, true, true)
		for range 10 {
			r.pass(4*time.Minute, false, false)
			r.pass(5*time.Second, false, true) // written, decoded a moment later
			r.pass(5*time.Second, true, false)
		}
		r.expect(t)
	})
	t.Run("single burst without a frame", func(t *testing.T) {
		r := newStaleRig()
		r.pass(time.Minute, true, true)
		r.pass(5*time.Second, false, true)
		r.pass(time.Hour, false, false)
		r.expect(t)
	})
	t.Run("locked", func(t *testing.T) {
		r := newStaleRig()
		r.pass(time.Minute, true, true)
		r.locked = true
		r.pass(time.Hour, false, true)
		r.expect(t)
		// The time spent locked does not count after unlocking.
		r.locked = false
		r.pass(55*time.Second, false, true)
		r.expect(t)
		r.pass(5*time.Second, true, true)
		r.expect(t)
	})
	t.Run("no recording", func(t *testing.T) {
		r := newStaleRig()
		r.m.newest = func() (string, error) { return "", errors.New("none") }
		r.pass(time.Hour, false, true)
		r.expect(t)
	})
}

func TestStaleAfter(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		time.Second: time.Minute, 5 * time.Second: time.Minute, time.Minute: 5 * time.Minute,
	} {
		if got := staleAfter(in); got != want {
			t.Errorf("staleAfter(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestRecordLoopReportsLock(t *testing.T) {
	ev := newFakeEvents(true)
	states := make(chan bool, 8)
	a, b, _ := newFakePair()
	runLoop(t, loopConfig{segment: time.Hour, healthCheck: time.Hour, events: ev, onLocked: func(l bool) { states <- l }}, a, b)
	next := func(want bool) {
		t.Helper()
		select {
		case got := <-states:
			if got != want {
				t.Fatalf("locked = %v, want %v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("lock state not reported")
		}
	}
	next(true)
	ev.ch <- evUnlocked
	next(false)
	ev.ch <- evLocked
	next(true)
}
