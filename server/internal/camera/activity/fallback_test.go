package activity

import (
	"context"
	"errors"
	"image/color"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// scripted answers with a and b, or fails with err, and counts.
type scripted struct {
	mu    sync.Mutex // for tests in which a Sampler asks
	a, b  Activity
	from  Source
	err   error
	calls int
}

func (c *scripted) Classify(context.Context, Frame) (Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return Result{Activity: c.a, Second: c.b, Source: c.from, Inference: time.Millisecond}, c.err
}

func (c *scripted) fix() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = nil
}
func (c *scripted) Close() error { return c.err }

type fellBack struct{ paused, back int }

func (m *fellBack) RemotePaused() { m.paused++ }
func (m *fellBack) FellBack()     { m.back++ }

// changing returns a picture that differs from the last one.
func changing() func() Frame {
	n := uint8(0)
	return func() Frame { n += 40; return plain(color.RGBA{n, 100, 0, 255}, uint64(n)) }
}

func TestFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged strings.Builder
		remote, local := &scripted{a: Gaming, from: Remote}, &scripted{a: Terminal, from: Local}
		var m fellBack
		c := NewFallback(remote, local, &m, slog.New(slog.NewTextHandler(&logged, nil)))
		next := changing()
		step := func(when string, want Source, calls int) {
			t.Helper()
			before := remote.calls
			r, err := c.Classify(t.Context(), next())
			if err != nil || r.Source != want || remote.calls-before != calls {
				t.Errorf("%s: %+v, %v after %d requests; want %s after %d", when, r, err, remote.calls-before, want, calls)
			}
		}
		lines := func(when string, n int) {
			t.Helper()
			if got := strings.Count(logged.String(), "\n"); got != n {
				t.Errorf("%s: %d lines logged, want %d:\n%s", when, got, n, logged.String())
			}
		}
		step("at first", Remote, 1)
		broken := errors.New("HTTP status 500")
		remote.err = broken
		step("one failure", Local, 1)
		step("two", Local, 1)
		remote.err = nil
		step("it was only a moment", Remote, 1)
		lines("a moment", 0)

		// It is left alone for longer and longer, with one line in the log.
		remote.err = broken
		for range maxFailures {
			step("failing", Local, 1)
		}
		lines("paused", 1)
		for _, pause := range []time.Duration{1, 2, 4, 8, 15, 15} {
			time.Sleep(pause*time.Minute - time.Second)
			step("paused", Local, 0)
			time.Sleep(time.Second)
			step("tried again", Local, 1)
		}
		lines("still paused", 1)
		if !strings.Contains(logged.String(), "HTTP status 500") || m.paused != 6 || m.back != 2+maxFailures+12 {
			t.Errorf("%+v, %s", m, logged.String())
		}
		time.Sleep(maxPause)
		remote.err = nil
		step("it is back", Remote, 1)
		step("it is back", Remote, 1)
		lines("back", 2)
		// The next time begins with a short pause again.
		remote.err = broken
		for range maxFailures {
			step("failing again", Local, 1)
		}
		lines("the second time", 3)
		time.Sleep(minPause)
		step("the second time", Local, 1)

		if err := c.Close(); !errors.Is(err, broken) {
			t.Errorf("Close: %v", err)
		}
	})
}

func TestFallbackReusesAnUnchangedScreen(t *testing.T) {
	remote, local := &scripted{a: Gaming, from: Remote}, &scripted{a: Terminal, from: Local}
	c := NewFallback(remote, local, &fellBack{}, slog.New(slog.DiscardHandler))
	f := plain(color.RGBA{200, 0, 0, 255}, 1)
	for id := range uint64(3) {
		f.ID = id
		r, err := c.Classify(t.Context(), f)
		if err != nil || r.Activity != Gaming || (r.Inference > 0) != (id == 0) {
			t.Errorf("%d: %+v, %v", id, r, err)
		}
	}
	if remote.calls != 1 {
		t.Errorf("%d requests", remote.calls)
	}
	// The same picture is not sent again at once.
	remote.err = errors.New("broken")
	f = plain(color.RGBA{0, 200, 0, 255}, 9)
	for range 3 {
		if r, err := c.Classify(t.Context(), f); err != nil || r.Source != Local {
			t.Errorf("%+v, %v", r, err)
		}
	}
	if remote.calls != 2 || local.calls != 1 {
		t.Errorf("%d requests, %d local", remote.calls, local.calls)
	}
	// Neither has an answer: the next sample tries again.
	local.err = errors.New("broken too")
	f = plain(color.RGBA{0, 0, 200, 255}, 10)
	if _, err := c.Classify(t.Context(), f); !errors.Is(err, local.err) {
		t.Errorf("both failed: %v", err)
	}
	remote.err = nil
	if r, err := c.Classify(t.Context(), f); err != nil || r.Source != Remote {
		t.Errorf("after both failed: %+v, %v", r, err)
	}
	if _, err := c.Classify(t.Context(), Frame{}); err == nil {
		t.Error("no picture accepted")
	}
}

func TestFallbackWithoutALocalModel(t *testing.T) {
	var logged strings.Builder
	remote := &scripted{a: Gaming, from: Remote, err: errors.New("broken")}
	var m fellBack
	c := NewFallback(remote, nil, &m, slog.New(slog.NewTextHandler(&logged, nil)))
	next := changing()
	for range maxFailures + 1 {
		if r, err := c.Classify(t.Context(), next()); err != nil || r.Activity != Unknown || r.Source != Remote || !r.NoAnswer {
			t.Errorf("%+v, %v", r, err)
		}
	}
	if remote.calls != maxFailures || m != (fellBack{paused: 1}) || !strings.Contains(logged.String(), "counts as unknown") {
		t.Errorf("%d requests, %+v, %s", remote.calls, m, logged.String())
	}
	remote.err = nil
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

// Stopping the camera is not a failure of the remote model.
func TestFallbackInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	remote := &scripted{err: context.Canceled}
	local := &scripted{}
	var m fellBack
	c := NewFallback(remote, local, &m, slog.New(slog.DiscardHandler))
	if _, err := c.Classify(ctx, plain(color.RGBA{}, 1)); !errors.Is(err, context.Canceled) || c.failures != 0 || local.calls != 0 || m.back != 0 {
		t.Errorf("%v, %d failures, %+v", err, c.failures, m)
	}
}

// An answer that replaces the remote model's is only for now: on a screen
// that stays the same, the remote model is asked again until it answers.
func TestFallbackIsOnlyForNow(t *testing.T) {
	type sampled map[string]int
	still := func(t *testing.T, interval time.Duration, remote, local *scripted, steps func(wait func(time.Duration), m *recorded)) {
		synctest.Test(t, func(t *testing.T) {
			var l Classifier
			if local != nil {
				l = local
			}
			discard := slog.New(slog.DiscardHandler)
			var m recorded
			f := plain(color.RGBA{200, 0, 0, 255}, 1)
			s := Sampler{
				Classifier: NewFallback(remote, l, &fellBack{}, discard),
				Latest:     func() *Frame { return &f },
				Metrics:    &m, Log: discard, Keep: m.keep,
			}
			ctx, cancel := context.WithCancel(t.Context())
			stopped := make(chan struct{})
			go func() { defer close(stopped); s.Run(ctx, interval) }()
			wait := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
			wait(interval + time.Second) // after the first sample
			steps(wait, &m)
			cancel()
			<-stopped
		})
	}
	requests := func(t *testing.T, when string, c *scripted, want int) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.calls != want {
			t.Errorf("%s: %d requests, want %d", when, c.calls, want)
		}
	}
	broken := errors.New("timeout")

	t.Run("one failure", func(t *testing.T) {
		remote, local := &scripted{a: Gaming, from: Remote, err: broken}, &scripted{a: Terminal, from: Local}
		still(t, 5*time.Second, remote, local, func(wait func(time.Duration), m *recorded) {
			m.expect(t, "failed", sampled{"terminal": 1, "inferred 1ms": 1})
			remote.fix()
			wait(10 * time.Second)
			m.expect(t, "too soon", sampled{"terminal": 2, "skipped unchanged": 2})
			requests(t, "too soon", remote, 1)
			wait(5 * time.Second)
			m.expect(t, "asked again", sampled{"gaming": 1, "inferred 1ms": 1})
			wait(time.Hour)
			m.expect(t, "answered", sampled{"gaming": 720, "skipped unchanged": 720})
			requests(t, "answered", remote, 2)
			requests(t, "local", local, 1)
		})
	})
	t.Run("two activities", func(t *testing.T) {
		remote, local := &scripted{a: SoftwareDevelopment, b: Gaming, from: Remote, err: broken}, &scripted{a: Terminal, from: Local}
		still(t, 5*time.Second, remote, local, func(wait func(time.Duration), m *recorded) {
			// The local model has one, which is only for now.
			m.expect(t, "failed", sampled{"terminal": 1, "inferred 1ms": 1})
			remote.fix()
			wait(15 * time.Second)
			m.expect(t, "asked again", sampled{"terminal": 2, "0.5 remote software_development": 1, "0.5 remote gaming": 1, "inferred 1ms": 1, "skipped unchanged": 2})
			wait(time.Hour)
			m.expect(t, "answered", sampled{"0.5 remote software_development": 720, "0.5 remote gaming": 720, "skipped unchanged": 720})
			requests(t, "answered", remote, 2)
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.total != 724 { // one for each sample
				t.Errorf("724 samples add up to %v", m.total)
			}
			if want := []Source{Local, Remote}; !slices.Equal(m.kept, want) { // each answer once, not each activity
				t.Errorf("kept the picture for %v, want %v", m.kept, want)
			}
		})
	})
	t.Run("every sample at 15s", func(t *testing.T) {
		remote, local := &scripted{a: Gaming, from: Remote, err: broken}, &scripted{a: Terminal, from: Local}
		still(t, 15*time.Second, remote, local, func(wait func(time.Duration), _ *recorded) {
			wait(15 * time.Second)
			requests(t, "the next sample", remote, 2)
		})
	})
	t.Run("paused", func(t *testing.T) {
		remote, local := &scripted{a: Gaming, from: Remote, err: broken}, &scripted{a: Terminal, from: Local}
		still(t, 5*time.Second, remote, local, func(wait func(time.Duration), m *recorded) {
			wait(30 * time.Second)
			requests(t, "failing", remote, maxFailures)
			remote.fix()
			wait(minPause - 5*time.Second)
			requests(t, "paused", remote, maxFailures)
			m.expect(t, "paused", sampled{"terminal": 18, "inferred 1ms": 1, "skipped unchanged": 17})
			wait(5 * time.Second)
			requests(t, "after the pause", remote, maxFailures+1)
			wait(time.Hour)
			requests(t, "answered", remote, maxFailures+1)
			requests(t, "local", local, 1)
		})
	})
	t.Run("no local model", func(t *testing.T) {
		remote := &scripted{a: Gaming, from: Remote, err: broken}
		still(t, 5*time.Second, remote, nil, func(wait func(time.Duration), m *recorded) {
			remote.fix()
			wait(10 * time.Second)
			requests(t, "too soon", remote, 1)
			m.expect(t, "too soon", sampled{"unknown": 3, "skipped error": 3})
			wait(time.Hour)
			requests(t, "answered", remote, 2)
			m.expect(t, "answered", sampled{"gaming": 720, "inferred 1ms": 1, "skipped unchanged": 719})
		})
	})
	t.Run("unknown is an answer", func(t *testing.T) {
		remote, local := &scripted{a: Unknown, from: Remote}, &scripted{a: Terminal, from: Local}
		still(t, 5*time.Second, remote, local, func(wait func(time.Duration), _ *recorded) {
			wait(time.Hour)
			requests(t, "remote", remote, 1)
			requests(t, "local", local, 0)
		})
	})
}
