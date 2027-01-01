package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// slowShell answers requests to record one after the other, each when told
// to, like GNOME Shell on a busy disk after a login.
type slowShell struct {
	mu        sync.Mutex
	requests  int
	stops     int
	recording int
	answer    chan error
}

func (s *slowShell) counts() (requests, stops, recording int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, s.stops, s.recording
}

type slowClient struct{ *dbusScreencaster }

func (slowClient) Ping() error { return nil }

func (s *slowShell) client(name string) slowClient {
	return slowClient{&dbusScreencaster{
		wait: 5 * time.Millisecond,
		call: func(string) (string, error) {
			s.mu.Lock()
			s.requests++
			s.mu.Unlock()
			if err := <-s.answer; err != nil {
				return "", err
			}
			s.mu.Lock()
			s.recording++
			s.mu.Unlock()
			return name + ".mp4", nil
		},
		stop: func() error {
			s.mu.Lock()
			s.stops++
			s.recording--
			s.mu.Unlock()
			return nil
		},
	}}
}

// A request that GNOME Shell is slow to answer is waited for, and no other one
// is sent meanwhile: it would only queue behind the first.
func TestRecordLoopWaitsForASlowShell(t *testing.T) {
	shell := &slowShell{answer: make(chan error)}
	ev := newFakeEvents(false)
	cfg := loopConfig{
		segment: 300 * time.Millisecond, healthCheck: time.Hour, recoverDelay: time.Millisecond,
		pendingPoll: 2 * time.Millisecond, events: ev,
	}
	stop := runLoop(t, cfg, shell.client("a"), shell.client("b"))
	requests := func() int { n, _, _ := shell.counts(); return n }
	waitFor(t, time.Second, "the first request", func() bool { return requests() == 1 })
	ev.ch <- evScreencastError // any reason to start again
	time.Sleep(60 * time.Millisecond)
	if n := requests(); n != 1 {
		t.Fatalf("%d requests while the first is unanswered", n)
	}
	// A refusal is an answer: now another request is fine.
	shell.answer <- errors.New("pipeline failed")
	waitFor(t, time.Second, "another request", func() bool { return requests() == 2 })
	shell.answer <- nil
	waitFor(t, time.Second, "recording", func() bool { _, _, r := shell.counts(); return r == 1 })

	// The next segment: the one being recorded goes on until it has started.
	waitFor(t, 2*time.Second, "the next segment's request", func() bool { return requests() == 3 })
	time.Sleep(40 * time.Millisecond)
	if n, stops, r := shell.counts(); n != 3 || stops != 0 || r != 1 {
		t.Fatalf("while waiting for the next segment: %d requests, %d stops, %d recording", n, stops, r)
	}
	shell.answer <- nil
	waitFor(t, time.Second, "the switch", func() bool { _, stops, r := shell.counts(); return stops == 1 && r == 1 })
	if err := stop(); err != nil {
		t.Error(err)
	}
	if _, _, r := shell.counts(); r != 0 {
		t.Errorf("%d recordings left", r)
	}
}

func TestPendingStart(t *testing.T) {
	shell := &slowShell{answer: make(chan error, 1)}
	c := shell.client("a")
	if _, err := c.Start(""); !errors.Is(err, errStartPending) {
		t.Fatalf("err = %v", err)
	}
	p := c.pending
	// An answer from long ago: that recording may have ended since.
	shell.answer <- nil
	<-p.answered
	p.at = p.at.Add(-time.Minute)
	shell.answer <- nil
	if file, err := c.Start(""); err != nil || file != "a.mp4" {
		t.Fatalf("%q, %v", file, err)
	}
	if n, stops, r := shell.counts(); n != 2 || stops != 1 || r != 1 {
		t.Errorf("%d requests, %d stops, %d recording", n, stops, r)
	}
	// No answer at all ends the loop.
	if _, err := c.Start(""); !errors.Is(err, errStartPending) {
		t.Fatalf("err = %v", err)
	}
	c.pending.sent = time.Now().Add(-startGiveUp - time.Second)
	err := recordLoop(t.Context(), loopConfig{segment: time.Hour, healthCheck: time.Hour}, c, shell.client("b"))
	if !errors.Is(err, errStartUnanswered) {
		t.Errorf("recordLoop = %v", err)
	}
	shell.answer <- nil
}

// What was recorded before snoopy started, perhaps in the last login, is not
// the screen now.
func TestNewerThanNow(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mod time.Time) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write("old.mp4", now.Add(10*time.Hour)) // the clock was wrong then
	newest := newerThanNow(dir)
	if p, err := newest(dir); err == nil {
		t.Errorf("an old recording: %s", p)
	}
	write("new.mp4", now)
	if p, err := newest(dir); err != nil || filepath.Base(p) != "new.mp4" {
		t.Errorf("newest = %q, %v", p, err)
	}
}
