// Package activity tells roughly what someone is doing on the screen, by
// comparing its picture with descriptions of a few activities (zero-shot
// classification with a CLIP-family model). Everything in this package
// happens in this process: nothing is sent anywhere. Package remote asks a
// model elsewhere instead, and Fallback combines the two.
//
// Only the image encoder runs here. What the descriptions (prompts.go) mean
// to the model is worked out beforehand by "snoopy-camera fetch-model" or
// "import-model" (package modeldir) and stored in the model directory (see
// Model).
//
// The encoder needs cgo and ONNX Runtime and is only built with the "onnx"
// build tag; without it, Open returns ErrNotBuilt and the rest still works.
package activity

import (
	"context"
	"errors"
	"image"
	"math"
	"time"
)

// Activity is what the screen shows.
type Activity string

// The activities. Unknown is not one the model is asked about: it is the
// answer when no other is convincing.
const (
	Gaming              Activity = "gaming"
	Terminal            Activity = "terminal"
	WebBrowsing         Activity = "web_browsing"
	SoftwareDevelopment Activity = "software_development"
	OfficeProductivity  Activity = "office_productivity"
	VideoPlayback       Activity = "video_playback"
	Messaging           Activity = "messaging"
	Desktop             Activity = "desktop"
	Unknown             Activity = "unknown"
)

// Activities are those that the model chooses from, in a fixed order.
var Activities = [8]Activity{
	Gaming, Terminal, WebBrowsing, SoftwareDevelopment,
	OfficeProductivity, VideoPlayback, Messaging, Desktop,
}

// ErrNotBuilt means that this binary was built without the "onnx" tag.
var ErrNotBuilt = errors.New("activity classification is not built into this binary")

// ErrNoModel means that there is no model directory, or nothing in it.
var ErrNoModel = errors.New("there is no model")

// Frame is a decoded picture of the screen. It must not change any more.
type Frame struct {
	Image *image.YCbCr    // 4:2:0, full range
	Rect  image.Rectangle // the part of Image that shows the screen, on even coordinates
	ID    uint64          // differs between pictures

	// When it was taken, and whose screen it shows. The model is not told.
	At   time.Time
	User string
}

// Result is the outcome of one classification.
type Result struct {
	Activity Activity
	// Second is the other activity if two share the screen, and then neither
	// is Unknown; otherwise it is empty. Only the remote model finds two.
	Second Activity
	Score  float64 // probability of the best match, also if it was rejected
	Margin float64 // how far that is above the second best
	// Scores are the probabilities of Activities, in their order.
	Scores [len(Activities)]float64

	Source Source // which model answered

	// NoAnswer means that there was no model to ask, so that the activity is
	// Unknown only for now.
	NoAnswer bool

	// Provisional means that a better answer may come later: the classifier
	// should be given the same picture again, and decides when to try.
	Provisional bool

	// Inference is how long the model ran, or 0 if it did not have to
	// because the screen looks as it did the last time.
	Inference time.Duration
}

// Names returns the activity, or both, for a person to read.
func (r Result) Names() string {
	if r.Second == "" {
		return string(r.Activity)
	}
	return string(r.Activity) + " + " + string(r.Second)
}

// Source is where a model runs.
type Source string

// Sources.
const (
	Local  Source = "local"
	Remote Source = "remote"
)

// Classifier classifies one picture at a time; it is not safe for
// concurrent use.
type Classifier interface {
	Classify(context.Context, Frame) (Result, error)
	Close() error
}

// Limits is when to believe the model.
type Limits struct {
	Threshold float64 // least probability of the best match
	Margin    float64 // least distance to the second best
}

// Overrides replace the limits that a model comes with, if not nil.
type Overrides struct {
	Threshold, Margin *float64
}

// Info says what Open loaded.
type Info struct {
	Model   string
	Limits  Limits
	Runtime string // version of ONNX Runtime
}

// decide turns an image embedding into a result. It answers Unknown unless
// the best match passes both limits, and for anything that is not a number.
func (m *Model) decide(embedding []float32, l Limits) Result {
	r := Result{Activity: Unknown, Source: Local}
	var norm float64
	for _, v := range embedding {
		norm += float64(v) * float64(v)
	}
	norm = math.Sqrt(norm)
	if !(norm > 0) || math.IsInf(norm, 0) || len(embedding) != m.dim() {
		return r
	}
	var logits [len(Activities)]float64
	top := math.Inf(-1)
	for i, a := range Activities {
		var dot float64
		for j, v := range m.Embeddings[a] {
			dot += float64(v) * float64(embedding[j])
		}
		logits[i] = m.LogitScale * dot / norm
		top = max(top, logits[i])
	}
	var sum float64
	for i := range Activities {
		logits[i] = math.Exp(logits[i] - top)
		sum += logits[i]
	}
	best, first, second := Unknown, 0.0, 0.0
	for i, a := range Activities {
		r.Scores[i] = logits[i] / sum
		switch p := r.Scores[i]; {
		case p > first:
			best, first, second = a, p, first
		case p > second:
			second = p
		}
	}
	r.Score, r.Margin = first, first-second
	if r.Score >= l.Threshold && r.Margin >= l.Margin && r.Margin > 0 {
		r.Activity = best
	}
	return r
}

// DefaultLimits are for a model that does not come with its own. They rather
// answer Unknown than something wrong, and were chosen for modeldir.TinyCLIP
// together with Prompts.
var DefaultLimits = Limits{Threshold: 0.7, Margin: 0.6}
