package archive

import (
	"context"
	"time"
)

// Operations, as they are called in the metrics and the log.
const (
	OpSegments = "segments"
	OpFrames   = "frames"
	OpFrame    = "frame"
	OpClassify = "classify"
	OpClip     = "clip_info"
	OpVideo    = "video"
)

// Caller is who is asking, and how.
type Caller struct {
	Address string
	Via     string // http or mcp
}

type callerKey struct{}

// WithCaller remembers the caller for Event.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// Event is one question that was answered, for the log and the metrics.
type Event struct {
	Caller
	Operation string
	From, To  time.Time // the same for a single frame
	User      string    // as asked for
	Err       error
}

// Watched tells observe about each question to a.
func Watched(a Archive, observe func(context.Context, Event)) Archive { return watched{a, observe} }

type watched struct {
	a       Archive
	observe func(context.Context, Event)
}

func (w watched) tell(ctx context.Context, op string, q Query, err error) {
	c, _ := ctx.Value(callerKey{}).(Caller)
	w.observe(ctx, Event{c, op, q.From, q.To, q.User, err})
}

func (w watched) Segments(ctx context.Context, q Query) (Segments, error) {
	r, err := w.a.Segments(ctx, q)
	w.tell(ctx, OpSegments, q, err)
	return r, err
}

func (w watched) Frames(ctx context.Context, q Query, limit int) (Frames, error) {
	r, err := w.a.Frames(ctx, q, limit)
	w.tell(ctx, OpFrames, q, err)
	return r, err
}

func (w watched) Frame(ctx context.Context, at At) (Frame, []byte, error) {
	f, b, err := w.a.Frame(ctx, at)
	w.tell(ctx, OpFrame, Query{at.Time, at.Time, at.User}, err)
	return f, b, err
}

func (w watched) Classify(ctx context.Context, at At) (Classification, error) {
	c, err := w.a.Classify(ctx, at)
	w.tell(ctx, OpClassify, Query{at.Time, at.Time, at.User}, err)
	return c, err
}

func (w watched) Clip(ctx context.Context, q Query) (Clip, error) {
	c, err := w.a.Clip(ctx, q)
	w.tell(ctx, OpClip, q, err)
	return c, err
}

func (w watched) Video(ctx context.Context, q Query) (*Video, error) {
	v, err := w.a.Video(ctx, q)
	w.tell(ctx, OpVideo, q, err)
	return v, err
}
