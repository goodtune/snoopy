// Package archivetest is an archive in memory, for tests.
package archivetest

import (
	"context"
	"io"
	"strings"
	"time"

	"snoopy/internal/archive"
)

// Archive has the same few things whatever the time. Set Err to make all
// fail.
type Archive struct {
	Err   error
	Asked []string // operations, with their user
}

// Start is when everything in it happened, and Bytes its video.
var Start = time.Date(2027, 3, 5, 16, 2, 11, 250e6, time.UTC)

// Contents.
const (
	Video = "not really a video"
	JPEG  = "\xff\xd8not really a picture"
)

func (a *Archive) ask(op, user string) error {
	a.Asked = append(a.Asked, strings.TrimSpace(op+" "+user))
	return a.Err
}

// Segments implements archive.Archive.
func (a *Archive) Segments(_ context.Context, q archive.Query) (archive.Segments, error) {
	return archive.Segments{Segments: []archive.Segment{{ID: "2027-03-05_16-02-11_alex", User: "alex", Start: Start, End: Start.Add(time.Minute), Bytes: 5}}}, a.ask(archive.OpSegments, q.User)
}

// Frame is the frame that it has.
var Frame = archive.Frame{ID: "20270305T160211.250Z_alex", User: "alex", Time: Start, Bytes: int64(len(JPEG))}

// Frames implements archive.Archive.
func (a *Archive) Frames(_ context.Context, q archive.Query, limit int) (archive.Frames, error) {
	next := Start.Add(time.Duration(limit) * time.Second)
	return archive.Frames{Frames: []archive.Frame{Frame}, Next: &next}, a.ask(archive.OpFrames, q.User)
}

// Frame implements archive.Archive.
func (a *Archive) Frame(_ context.Context, at archive.At) (archive.Frame, []byte, error) {
	return Frame, []byte(JPEG), a.ask(archive.OpFrame, at.User)
}

// Classify implements archive.Archive. The screen is split.
func (a *Archive) Classify(_ context.Context, at archive.At) (archive.Classification, error) {
	return archive.Classification{User: "alex", Time: Start, Activities: []string{"software_development", "gaming"}, Source: "remote"}, a.ask(archive.OpClassify, at.User)
}

// Clip implements archive.Archive.
func (a *Archive) Clip(_ context.Context, q archive.Query) (archive.Clip, error) {
	return clip(), a.ask(archive.OpClip, q.User)
}

func clip() archive.Clip {
	next := Start.Add(time.Hour)
	return archive.Clip{User: "alex", Start: Start, End: Start.Add(time.Minute), Next: &next, Bytes: int64(len(Video))}
}

// Video implements archive.Archive.
func (a *Archive) Video(_ context.Context, q archive.Query) (*archive.Video, error) {
	return &archive.Video{Clip: clip(), WriterTo: strings.NewReader(Video), Closer: io.NopCloser(nil)}, a.ask(archive.OpVideo, q.User)
}
