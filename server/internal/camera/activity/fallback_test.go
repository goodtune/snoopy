package activity

import (
	"context"
	"errors"
	"image/color"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// scripted answers with a, or fails with err, and counts.
type scripted struct {
	a     Activity
	from  Source
	err   error
	calls int
}

func (c *scripted) Classify(context.Context, Frame) (Result, error) {
	c.calls++
	return Result{Activity: c.a, Source: c.from, Inference: time.Millisecond}, c.err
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
	// The local answer is as good: the same picture is not sent again.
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
	f := plain(color.RGBA{200, 0, 0, 255}, 1)
	for range maxFailures + 1 { // the same picture is tried again, for it has no answer yet
		if r, err := c.Classify(t.Context(), f); err != nil || r.Activity != Unknown || r.Source != Remote || !r.NoAnswer {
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
