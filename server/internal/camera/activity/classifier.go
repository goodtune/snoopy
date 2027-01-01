package activity

import (
	"bytes"
	"context"
	"fmt"
	"time"
)

// encoder runs the model. Both slices are the same memory for its whole
// life.
type encoder interface {
	input() []float32 // 3 x size x size, to be filled before run
	run() ([]float32, error)
	close() error
}

// sameDelta is how much the small picture's bytes may differ on average from
// the last one the model saw to count as the same screen. A blinking cursor,
// a clock or compression noise stays far below it. The comparison is always
// with what the model saw, so slow changes add up.
const sameDelta = 0.5

// classifier is everything around the encoder.
type classifier struct {
	model  *Model
	limits Limits
	pre    *preprocessor
	enc    encoder

	seen []byte // the small picture of last, or empty
	last Result
}

func newClassifier(m *Model, l Limits, e encoder) *classifier {
	return &classifier{model: m, limits: l, pre: newPreprocessor(m), enc: e}
}

func (c *classifier) Close() error { return c.enc.close() }

func (c *classifier) Classify(_ context.Context, f Frame) (Result, error) {
	if err := c.pre.run(f); err != nil {
		return Result{}, err
	}
	if same(c.seen, c.pre.rgb) {
		r := c.last
		r.Inference = 0
		return r, nil
	}
	c.pre.fill(c.enc.input())
	start := time.Now()
	out, err := c.enc.run()
	took := time.Since(start)
	if err != nil {
		c.seen = c.seen[:0]
		return Result{}, fmt.Errorf("inference: %w", err)
	}
	r := c.model.decide(out, c.limits)
	r.Inference = max(took, 1)
	c.seen = append(c.seen[:0], c.pre.rgb...)
	c.last = r
	return r, nil
}

func same(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if bytes.Equal(a, b) {
		return true
	}
	sum := 0
	for i, v := range a {
		d := int(v) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) <= sameDelta*float64(len(a))
}
