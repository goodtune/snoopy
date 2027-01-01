package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"
)

const (
	// staleAfter is how long the live picture may go without a new frame,
	// while the recording grows, before it is reported as stale.
	staleAfter = time.Minute
	// staleCheckEvery is how often the picture's age is checked.
	staleCheckEvery = 5 * time.Second
)

// staleMonitor warns when the recording grows but no frame of it reaches the
// live view. In the recorder's log nothing else shows that, and snoopy-camera,
// which keeps showing the last picture for a while, cannot tell why.
//
// The clock for a warning starts when the file is first seen growing after
// the last frame, not at the last frame: muxers buffer, so on a static screen
// a file may stay unchanged for minutes and then grow just before its frames
// are decoded.
type staleMonitor struct {
	after time.Duration
	// frame returns the sequence number and time of the newest frame.
	frame func() (uint64, time.Time)
	// current returns the recording in progress, "" before the first.
	current func() string
	stat    func(string) (os.FileInfo, error)
	locked  func() bool
	log     *slog.Logger
	onStale func(bool) // told when stale changes; nil means nobody asks

	started   time.Time // first check
	lastSeq   uint64
	lastFrame time.Time // zero before the first frame
	path      string
	size      int64
	growing   time.Time // first growth since the last frame; zero if none
	lastGrew  time.Time
	stale     bool
}

func (m *staleMonitor) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		m.check(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// since is when the picture last changed, or when watching began.
func (m *staleMonitor) since() time.Time {
	if m.lastFrame.IsZero() {
		return m.started
	}
	return m.lastFrame
}

// check looks at the frame and the file once. It logs once when the picture
// becomes stale and once when frames resume.
func (m *staleMonitor) check(now time.Time) {
	if m.started.IsZero() {
		m.started = now
	}
	grew := m.grew()
	if seq, at := m.frame(); seq != m.lastSeq {
		if m.stale {
			m.log.Info(fmt.Sprintf("Live view: new frames again after %s", at.Sub(m.since()).Round(time.Second)))
			m.tell(false)
		}
		m.lastSeq, m.lastFrame = seq, at
		m.stale, m.growing = false, time.Time{}
		return
	}
	if m.locked() {
		m.growing = time.Time{} // nothing is recorded, so nothing is missing
		return
	}
	if grew {
		m.lastGrew = now
		if m.growing.IsZero() {
			m.growing = now
		}
	}
	if m.stale || m.growing.IsZero() || now.Sub(m.growing) < m.after {
		return
	}
	if now.Sub(m.lastGrew) >= m.after {
		m.growing = time.Time{} // a single burst, long over
		return
	}
	m.stale = true
	m.log.Warn(fmt.Sprintf("WARNING: live view is stale: no new frame for %s although the recording is growing (snoopy-camera gets no new picture)",
		now.Sub(m.since()).Round(time.Second)), recordingAttr(m.path))
	m.tell(true)
}

func (m *staleMonitor) tell(stale bool) {
	if m.onStale != nil {
		m.onStale(stale)
	}
}

// grew reports whether the recording changed since the last call.
func (m *staleMonitor) grew() bool {
	path := m.current()
	if path == "" {
		return false
	}
	fi, err := m.stat(path)
	if err != nil {
		return false
	}
	first := m.path == ""
	changed := path != m.path || fi.Size() != m.size
	m.path, m.size = path, fi.Size()
	return changed && !first
}
