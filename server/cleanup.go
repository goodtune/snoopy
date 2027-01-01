package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// savedLog remembers when snoopy-camera reported the screen's video as
// saved, as spells without a gap.
type savedLog struct {
	mu     sync.Mutex
	spells []spell
}

type spell struct{ from, to time.Time }

const (
	// savedSlack is how much of a recording's start and end may be missing
	// from the saved video: the service needs a moment for the first picture
	// after a login or an unlock, and it reports every few seconds. A longer
	// silence is a gap.
	savedSlack = time.Minute
	savedKeep  = 48 * time.Hour
)

// Mark notes that the video up to now is saved.
func (l *savedLog) Mark(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(l.spells); n > 0 {
		if gap := now.Sub(l.spells[n-1].to); gap >= 0 && gap <= savedSlack {
			l.spells[n-1].to = now
			return
		}
	}
	l.spells = append(l.spells, spell{now, now})
	for now.Sub(l.spells[0].to) > savedKeep {
		l.spells = l.spells[1:]
	}
}

// Covers reports whether everything between from and to was saved.
func (l *savedLog) Covers(from, to time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.spells {
		if !s.from.After(from.Add(savedSlack)) && !s.to.Before(to.Add(-savedSlack)) {
			return true
		}
	}
	return false
}

// cleaner deletes recordings that snoopy-camera has saved in a place of its
// own. GNOME Shell can only record to a file of the user's, which snoopy
// needs for the live picture until the next one starts. Only recordings
// that start while it runs are considered: it never touches older ones.
type cleaner struct {
	dir     string
	covers  func(from, to time.Time) bool
	log     *slog.Logger
	started map[string]time.Time // zero: there before the cleaner was
}

// Run looks for finished recordings until ctx is done.
func (c *cleaner) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		c.sweep(time.Now(), false)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweep deletes every saved recording but the newest, which is still being
// written, unless recording has ended.
func (c *cleaner) sweep(now time.Time, ended bool) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type recording struct {
		path string
		end  time.Time
	}
	var found []recording
	newest := -1
	present := map[string]bool{}
	for _, e := range entries {
		if x := filepath.Ext(e.Name()); x != ".webm" && x != ".mp4" {
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		p := filepath.Join(c.dir, e.Name())
		present[p] = true
		found = append(found, recording{p, fi.ModTime()})
		if newest < 0 || fi.ModTime().After(found[newest].end) {
			newest = len(found) - 1
		}
	}
	first := c.started == nil
	if first {
		c.started = map[string]time.Time{}
	}
	for p := range c.started {
		if !present[p] {
			delete(c.started, p)
		}
	}
	for i, r := range found {
		start, known := c.started[r.path]
		if !known {
			if !first {
				start = now
			}
			c.started[r.path] = start
		}
		// Two recordings overlap for a moment when one follows the other.
		busy := i == newest || now.Sub(r.end) < savedSlack
		if start.IsZero() || (busy && !ended) || !c.covers(start, r.end) {
			continue
		}
		if err := os.Remove(r.path); err != nil {
			c.log.Warn(fmt.Sprintf("Could not delete %s, which snoopy-camera has saved: %v", filepath.Base(r.path), err), recordingAttr(r.path))
			continue
		}
		c.log.Info(fmt.Sprintf("Deleted %s: snoopy-camera has saved it", filepath.Base(r.path)), recordingAttr(r.path))
	}
}
