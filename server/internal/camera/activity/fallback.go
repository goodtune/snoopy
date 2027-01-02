package activity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// After maxFailures in a row, Fallback leaves the remote model alone for
// minPause, and twice as long each time that it still fails then.
const (
	maxFailures = 3
	minPause    = time.Minute
	maxPause    = 15 * time.Minute
)

// retryAfter is the least time between two requests for a screen that stays
// the same. It is a little less than 15 seconds, so that samples every 15
// seconds can all try, even if the timer is not exact.
const retryAfter = 14 * time.Second

// FallbackMetrics receives what Fallback does.
type FallbackMetrics interface {
	// RemotePaused is called when the remote model is not asked because
	// it failed the last times.
	RemotePaused()
	// FellBack is called when the local model answers instead.
	FellBack()
}

// Fallback asks a remote model and, if that fails for any reason, a local
// one. It does not ask again while the screen looks the same, unless the
// answer is not the remote model's: that one is provisional.
type Fallback struct {
	remote, local Classifier // local may be nil
	metrics       FallbackMetrics
	log           *slog.Logger

	pre  *preprocessor // the whole screen, small, to see whether it changed
	seen []byte        // what last is the answer for, or empty
	last Result

	failures int // in a row
	pause    time.Duration
	until    time.Time // when to try again: the same screen, or any after maxFailures
}

// NewFallback returns a classifier that owns the others. Without a local one
// (nil), the screen counts as unknown while the remote one fails.
func NewFallback(remote, local Classifier, m FallbackMetrics, log *slog.Logger) *Fallback {
	return &Fallback{
		remote: remote, local: local, metrics: m, log: log,
		pre: newPreprocessor(&Model{Size: 224, Crop: Squash, Interpolation: Bilinear, Std: [3]float32{1, 1, 1}}),
	}
}

// Close closes both classifiers.
func (c *Fallback) Close() error {
	err := c.remote.Close()
	if c.local != nil {
		err = errors.Join(err, c.local.Close())
	}
	return err
}

// Classify implements Classifier.
func (c *Fallback) Classify(ctx context.Context, f Frame) (Result, error) {
	if err := c.pre.run(f); err != nil {
		return Result{}, err
	}
	again := c.last
	again.Inference = 0
	unchanged := same(c.seen, c.pre.rgb)
	if unchanged && (!again.Provisional || time.Now().Before(c.until)) {
		return again, nil
	}
	r, ok := c.ask(ctx, f)
	switch {
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	case ok:
	case unchanged: // the provisional answer is still the best
		return again, nil
	case c.local == nil:
		r = Result{Activity: Unknown, Source: Remote, NoAnswer: true, Provisional: true}
	default:
		c.metrics.FellBack()
		var err error
		if r, err = c.local.Classify(ctx, f); err != nil {
			return Result{}, err
		}
		r.Provisional = true
	}
	c.seen = append(c.seen[:0], c.pre.rgb...)
	c.last = r
	return r, nil
}

// ask asks the remote model, at most once.
func (c *Fallback) ask(ctx context.Context, f Frame) (Result, bool) {
	paused := c.failures >= maxFailures
	if paused && time.Now().Before(c.until) {
		c.metrics.RemotePaused()
		return Result{}, false
	}
	start := time.Now()
	r, err := c.remote.Classify(ctx, f)
	switch {
	case ctx.Err() != nil:
		return Result{}, false
	case err == nil:
		if paused {
			c.log.Info("remote activity classification works again")
		}
		c.failures, c.pause = 0, 0
		return r, true
	}
	if c.failures++; c.failures < maxFailures {
		c.until = start.Add(retryAfter)
		return Result{}, false
	}
	c.pause = min(max(2*c.pause, minPause), maxPause)
	c.until = time.Now().Add(c.pause)
	if !paused { // once, until it works again
		instead := "the local model answers"
		if c.local == nil {
			instead = "the screen counts as unknown"
		}
		c.log.Warn(fmt.Sprintf("WARNING: remote activity classification failed %d times in a row (%v): %s, and it is tried again in %v, then less and less often",
			c.failures, err, instead, c.pause))
	}
	return Result{}, false
}
