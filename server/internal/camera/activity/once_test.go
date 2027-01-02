package activity

import (
	"image/color"
	"testing"
)

// TestOnce: an old picture is always looked at, and leaves no trace.
func TestOnce(t *testing.T) {
	e := &fakeEncoder{in: make([]float32, 3*32*32)}
	c := newClassifier(testModel(), Limits{0.5, 0.1}, e)
	red, green := plain(color.RGBA{200, 0, 0, 255}, 1), plain(color.RGBA{0, 200, 0, 255}, 2)
	step := func(what string, r Result, err error, want Activity, runs int) {
		t.Helper()
		if err != nil || r.Activity != want || e.runs != runs {
			t.Errorf("%s: %+v, %v after %d runs; want %s after %d", what, r, err, e.runs, want, runs)
		}
	}
	r, err := c.Classify(t.Context(), red)
	step("the screen", r, err, Gaming, 1)
	r, err = Once(t.Context(), c, red)
	step("the same once more", r, err, Gaming, 2)
	r, err = Once(t.Context(), c, green)
	step("an old one", r, err, Terminal, 3)
	r, err = c.Classify(t.Context(), red)
	step("the screen, unchanged", r, err, Gaming, 3)
}
