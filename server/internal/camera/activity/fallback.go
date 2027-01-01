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

// FallbackMetrics receives what Fallback does.
type FallbackMetrics interface {
	// RemotePaused is called when the remote model is not asked because
	// it failed the last times.
	RemotePaused()
	// FellBack is called when the local model answers instead.
	FellBack()
}

// Fallback asks a remote model and, if that fails for any reason, a local
// one. It does not ask again while the screen looks the same.
type Fallback struct {
	remote, local Classifier // local may be nil
	metrics       FallbackMetrics
	log           *slog.Logger

	pre  *preprocessor // the whole screen, small, to see whether it changed
	seen []byte        // what last is the answer for, or empty
	last Result

	failures int // in a row
	pause    time.Duration
	until    time.Time // when to try again, after maxFailures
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
	if same(c.seen, c.pre.rgb) {
		r := c.last
		r.Inference = 0
		return r, nil
	}
	c.seen = c.seen[:0]
	r, ok := c.ask(ctx, f)
	switch {
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	case ok:
	case c.local == nil:
		return Result{Activity: Unknown, Source: Remote, NoAnswer: true}, nil
	default:
		c.metrics.FellBack()
		var err error
		if r, err = c.local.Classify(ctx, f); err != nil {
			return Result{}, err
		}
	}
	c.seen = append(c.seen, c.pre.rgb...)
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
