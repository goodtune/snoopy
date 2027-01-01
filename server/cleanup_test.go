package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"snoopy/internal/telemetry"
)

func TestSavedLog(t *testing.T) {
	t0 := time.Date(2027, 3, 5, 16, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	var l savedLog
	mark := func(from, to int) {
		for n := at(from); !n.After(at(to)); n = n.Add(10 * time.Second) {
			l.Mark(n)
		}
	}
	mark(1, 30)
	mark(40, 70)
	for _, tt := range []struct {
		from, to int
		want     bool
	}{
		{1, 30, true}, {0, 31, true}, {5, 20, true}, {40, 70, true},
		{0, 33, false}, {25, 45, false}, {31, 39, false}, {-5, 10, false}, {60, 80, false},
	} {
		if got := l.Covers(at(tt.from), at(tt.to)); got != tt.want {
			t.Errorf("%d to %d: %v", tt.from, tt.to, got)
		}
	}
	l.Mark(at(70 + 3*24*60))
	if len(l.spells) != 1 {
		t.Errorf("%d spells kept", len(l.spells))
	}
}

func TestCleanerDeletesOnlyWhatIsSaved(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 3, 5, 16, 0, 0, 0, time.UTC)
	path := func(n string) string { return filepath.Join(dir, n) }
	touch := func(n string) {
		t.Helper()
		if err := os.WriteFile(path(n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path(n), now, now); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(n string) bool { _, err := os.Stat(path(n)); return err == nil }
	saving := true
	var l savedLog
	c := &cleaner{dir: dir, covers: l.Covers, log: telemetry.Logf(t.Logf)}
	record := func(n string, d time.Duration) {
		for end := now.Add(d); now.Before(end); now = now.Add(5 * time.Second) {
			touch(n)
			if saving {
				l.Mark(now)
			}
			c.sweep(now, false)
		}
	}
	touch("before.webm")
	touch("notes.txt")
	c.sweep(now, false)

	record("one.webm", 10*time.Minute)
	if !exists("one.webm") {
		t.Fatal("deleted the recording in progress")
	}
	record("two.mp4", 10*time.Minute)
	if exists("one.webm") {
		t.Error("a saved recording is kept")
	}
	saving = false
	record("two.mp4", 5*time.Minute)
	saving = true
	record("three.webm", 10*time.Minute)
	if !exists("two.mp4") {
		t.Error("deleted a recording that was saved only in part")
	}
	c.sweep(now, true)
	if exists("three.webm") {
		t.Error("the last recording is kept after the end")
	}
	if !exists("two.mp4") || !exists("before.webm") || !exists("notes.txt") {
		t.Error("deleted something that was not saved")
	}
}
