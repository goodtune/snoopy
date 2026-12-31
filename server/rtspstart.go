package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// rtspProbeTimeout bounds `ffmpeg -encoders`. It takes well under a
	// second normally, but at login on a busy machine more than 15 s has
	// been seen.
	rtspProbeTimeout = 45 * time.Second

	rtspRetryMin = 5 * time.Second
	rtspRetryMax = 5 * time.Minute

	// rtspStartGrace is how long run waits for the first attempt before it
	// goes on without it: normally enough to advertise everything over mDNS
	// once, and too short to hold up recording.
	rtspStartGrace = 2 * time.Second
)

// rtspPermanentError marks a start failure that trying again cannot fix.
type rtspPermanentError struct{ error }

func (e rtspPermanentError) Unwrap() error { return e.error }

// rtspStarter starts the RTSP stream in the background and keeps trying,
// with backoff, while the failure may pass (a probe that timed out, a busy
// port). It logs once when it starts retrying and once when it succeeds.
type rtspStarter struct {
	start func(context.Context) (*rtspStreamer, error)
	// started is called once, when the stream is running.
	started                func()
	minBackoff, maxBackoff time.Duration
	logf                   func(string, ...any)

	cancel context.CancelFunc
	tried  chan struct{} // closed after the first attempt
	done   chan struct{}
	stream *rtspStreamer // valid once done is closed
}

// newRTSPStarter begins the first attempt. The caller must Close the result.
func newRTSPStarter(ctx context.Context, start func(context.Context) (*rtspStreamer, error), started func(), minBackoff, maxBackoff time.Duration, logf func(string, ...any)) *rtspStarter {
	ctx, cancel := context.WithCancel(ctx)
	r := &rtspStarter{
		start: start, started: started,
		minBackoff: minBackoff, maxBackoff: maxBackoff, logf: logf,
		cancel: cancel, tried: make(chan struct{}), done: make(chan struct{}),
	}
	go r.run(ctx)
	return r
}

func (r *rtspStarter) run(ctx context.Context) {
	defer close(r.done)
	var once sync.Once
	tried := func() { once.Do(func() { close(r.tried) }) }
	defer tried()
	delay := r.minBackoff
	for attempt := 1; ; attempt++ {
		stream, err := r.start(ctx)
		if err == nil {
			r.stream = stream
			if attempt > 1 {
				r.logf("RTSP: started at attempt %d", attempt)
			}
			r.started()
			return
		}
		if ctx.Err() != nil {
			return
		}
		var permanent rtspPermanentError
		if errors.As(err, &permanent) {
			r.logf("Warning: RTSP stream disabled: %v", err)
			return
		}
		if attempt == 1 {
			r.logf("Warning: RTSP stream not started: %v; retrying in the background (after %s, then at growing intervals up to %s)", err, r.minBackoff, r.maxBackoff)
		}
		tried()
		if waitPoll(ctx, delay) != nil {
			return
		}
		delay = min(delay*2, r.maxBackoff)
	}
}

// waitFirst waits until the first attempt is over, at most d.
func (r *rtspStarter) waitFirst(ctx context.Context, d time.Duration) {
	select {
	case <-r.tried:
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Close stops trying and closes the stream if it was started.
func (r *rtspStarter) Close() {
	r.cancel()
	<-r.done
	if r.stream != nil {
		r.stream.Close()
	}
}
