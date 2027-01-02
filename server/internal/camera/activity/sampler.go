package activity

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Skip is why a sample did not run the model.
type Skip string

// Reasons to skip a sample.
const (
	SkipNotLive   Skip = "not_live"  // locked, nobody logged in, or no picture
	SkipBusy      Skip = "busy"      // the last one is still being classified
	SkipUnchanged Skip = "unchanged" // the screen looks the same: counted again
	SkipError     Skip = "error"     // the picture could not be classified
)

// Metrics receives what the sampler does.
type Metrics interface {
	// Classified is called for every completed classification, including
	// one that repeats the last because the screen did not change: once with
	// the share 1, or for each of two activities with 0.5.
	Classified(a Activity, s Source, share float64)
	// Inferred is called with the time that each run of a model took, or each
	// answer of a remote one.
	Inferred(Source, time.Duration)
	// Skipped is called when a sample did not run the model.
	Skipped(Skip)
}

// Sampler classifies the newest picture of the screen every so often, in the
// background. It never queues: while one picture is being classified, the
// others are skipped.
type Sampler struct {
	Classifier Classifier
	// Latest returns the screen now, or nil if there is none to see.
	Latest  func() *Frame
	Metrics Metrics
	Log     *slog.Logger
	// Keep, if not nil, is called with each picture that a model has just
	// classified, and where. It must not wait.
	Keep func(Frame, Source)
}

// Run samples every interval until ctx is done, and returns once the
// classifier is no longer in use.
func (s *Sampler) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	s.run(ctx, t.C)
}

func (s *Sampler) run(ctx context.Context, ticks <-chan time.Time) {
	work, idle := make(chan Frame), make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.work(ctx, work, idle)
	}()
	defer func() {
		close(work)
		<-done
	}()
	idle <- struct{}{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		f := s.Latest()
		if f == nil {
			s.Metrics.Skipped(SkipNotLive)
			continue
		}
		select {
		case <-idle:
			work <- *f
		default:
			s.Metrics.Skipped(SkipBusy)
		}
	}
}

func (s *Sampler) work(ctx context.Context, frames <-chan Frame, idle chan<- struct{}) {
	var (
		last   Result
		lastID uint64
		have   bool // last is the final result for lastID
		failed bool
	)
	for f := range frames {
		r, err := last, error(nil)
		if r.Inference = 0; !have || f.ID != lastID {
			r, err = s.Classifier.Classify(ctx, f)
		}
		switch {
		case err != nil && ctx.Err() != nil: // interrupted, not failed
		case err != nil:
			have = false
			s.Metrics.Skipped(SkipError)
			if !failed {
				failed = true
				s.Log.Warn(fmt.Sprintf("WARNING: cannot classify the screen: %v", err))
			}
		default:
			last, lastID, have, failed = r, f.ID, !r.Provisional, false
			switch {
			case r.NoAnswer:
				s.Metrics.Skipped(SkipError)
			case r.Inference > 0:
				s.Metrics.Inferred(r.Source, r.Inference)
				if s.Keep != nil {
					s.Keep(f, r.Source)
				}
			default:
				s.Metrics.Skipped(SkipUnchanged)
			}
			if r.Second == "" {
				s.Metrics.Classified(r.Activity, r.Source, 1)
			} else {
				s.Metrics.Classified(r.Activity, r.Source, 0.5)
				s.Metrics.Classified(r.Second, r.Source, 0.5)
			}
		}
		idle <- struct{}{}
	}
}
