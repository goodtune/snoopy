package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"snoopy/internal/archive"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/clip"
	"snoopy/internal/camera/onvif"
	"snoopy/internal/camera/stills"
	"snoopy/internal/telemetry"
)

const (
	// maxCuts is how many videos may be sent at a time: each keeps a
	// fragment in memory and reads the disk that the camera writes to.
	maxCuts = 2
	// maxSearches is how many questions are answered at a time; others wait.
	maxSearches = 2
)

// savedArchive is the camera's archive: what is on its disk. It implements
// archive.Archive.
type savedArchive struct {
	video    *clip.Library
	frames   stills.Library
	classify *onDemand
	cuts     chan struct{}
	searches chan struct{}
}

func newSavedArchive(cfg Config, c *onDemand) *savedArchive {
	return &savedArchive{
		video: clip.NewLibrary(cfg.VideoDir), frames: stills.Library{Dir: cfg.FramesDir}, classify: c,
		cuts: make(chan struct{}, maxCuts), searches: make(chan struct{}, maxSearches),
	}
}

func (a *savedArchive) search(ctx context.Context) (done func(), err error) {
	select {
	case a.searches <- struct{}{}:
		return func() { <-a.searches }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *savedArchive) Segments(ctx context.Context, q archive.Query) (archive.Segments, error) {
	done, err := a.search(ctx)
	if err != nil {
		return archive.Segments{}, err
	}
	defer done()
	list, err := a.video.Segments(ctx, q.From, q.To, q.User)
	out := archive.Segments{Segments: []archive.Segment{}}
	for _, s := range list {
		if len(out.Segments) == archive.MaxSegments {
			out.Next = archive.Moment(s.Start)
			break
		}
		out.Segments = append(out.Segments, archive.Segment{ID: s.ID, User: s.User, Start: s.Start, End: s.End, Bytes: s.Bytes})
	}
	return out, err
}

func (a *savedArchive) Frames(ctx context.Context, q archive.Query, limit int) (archive.Frames, error) {
	done, err := a.search(ctx)
	if err != nil {
		return archive.Frames{}, err
	}
	defer done()
	list, next, err := a.frames.List(ctx, q.From, q.To, q.User, limit)
	out := archive.Frames{Frames: []archive.Frame{}, Next: archive.Moment(next)}
	for _, s := range list {
		out.Frames = append(out.Frames, frameOf(s))
	}
	return out, err
}

func frameOf(s stills.Still) archive.Frame {
	return archive.Frame{ID: s.ID(), User: s.User, Time: s.At, Bytes: s.Bytes}
}

func (a *savedArchive) Frame(ctx context.Context, at archive.At) (archive.Frame, []byte, error) {
	done, err := a.search(ctx)
	if err != nil {
		return archive.Frame{}, nil, err
	}
	defer done()
	s, b, err := a.frames.At(ctx, at.Time, at.User, at.Within)
	if errors.Is(err, stills.ErrNothing) {
		err = archive.ErrNoFrame
	}
	return frameOf(s), b, err
}

func (a *savedArchive) Classify(ctx context.Context, at archive.At) (archive.Classification, error) {
	f, b, err := a.Frame(ctx, at)
	if err != nil {
		return archive.Classification{}, err
	}
	r, err := a.classify.ask(ctx, b)
	if err != nil {
		return archive.Classification{}, err
	}
	activities := []string{string(r.Activity)}
	if r.Second != "" {
		activities = append(activities, string(r.Second))
	}
	return archive.Classification{User: f.User, Time: f.Time, Activities: activities, Source: string(r.Source)}, nil
}

func (a *savedArchive) cut(ctx context.Context, q archive.Query) (*clip.Cut, archive.Clip, error) {
	done, err := a.search(ctx)
	if err != nil {
		return nil, archive.Clip{}, err
	}
	defer done()
	c, err := a.video.Cut(ctx, q.From, q.To, q.User)
	if errors.Is(err, clip.ErrNothing) {
		err = archive.ErrNoVideo
	}
	if err != nil {
		return nil, archive.Clip{}, err
	}
	return c, archive.Clip{User: c.User, Start: c.Start, End: c.End, Next: archive.Moment(c.Next), Bytes: c.Bytes}, nil
}

func (a *savedArchive) Clip(ctx context.Context, q archive.Query) (archive.Clip, error) {
	_, c, err := a.cut(ctx, q)
	return c, err
}

type closer func()

func (c closer) Close() error { c(); return nil }

func (a *savedArchive) Video(ctx context.Context, q archive.Query) (*archive.Video, error) {
	select {
	case a.cuts <- struct{}{}:
	default:
		return nil, &archive.Error{Status: http.StatusServiceUnavailable, Text: "too many videos are being sent; try again soon", RetryAfter: 5 * time.Second}
	}
	free := sync.OnceFunc(func() { <-a.cuts })
	c, about, err := a.cut(ctx, q)
	if err != nil {
		free()
		return nil, err
	}
	return &archive.Video{Clip: about, WriterTo: c, Closer: closer(free)}, nil
}

// onDemand classifies saved pictures when somebody asks, with the models that
// the camera uses anyway. What they answer is not kept and not counted as what
// the screen shows.
type onDemand struct {
	limit int // for each minute
	now   func() time.Time

	mu    sync.Mutex
	asked []time.Time

	models atomic.Pointer[models] // nil while there are none
}

// models are what to ask, in this order. Either may be nil.
type models struct{ remote, local activity.Classifier } // safe for concurrent use

func newOnDemand(limit int) *onDemand { return &onDemand{limit: limit, now: time.Now} }

// allow counts a request.
func (o *onDemand) allow() error {
	if o.limit == 0 {
		return archive.Errorf(http.StatusForbidden, "classifying saved frames is turned off on that computer")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	for len(o.asked) > 0 && now.Sub(o.asked[0]).Abs() >= time.Minute {
		o.asked = o.asked[1:]
	}
	if len(o.asked) >= o.limit {
		return &archive.Error{
			Status: http.StatusTooManyRequests, RetryAfter: max(time.Minute-now.Sub(o.asked[0]), time.Second),
			Text: fmt.Sprintf("that computer classifies at most %d saved frames a minute", o.limit),
		}
	}
	o.asked = append(o.asked, now)
	return nil
}

func (o *onDemand) ask(ctx context.Context, picture []byte) (activity.Result, error) {
	m := o.models.Load()
	if m == nil && o.limit > 0 {
		return activity.Result{}, archive.Errorf(http.StatusServiceUnavailable, "activity classification is off on that computer")
	}
	if err := o.allow(); err != nil {
		return activity.Result{}, err
	}
	f, err := decodeStill(picture)
	if err != nil {
		return activity.Result{}, err
	}
	if m.remote != nil {
		r, err := m.remote.Classify(ctx, f)
		if err == nil || ctx.Err() != nil {
			return r, err
		}
		if m.local == nil { // the error is fit for the log, and so for the client
			return r, archive.Errorf(http.StatusBadGateway, "the remote model did not answer: %v", err)
		}
	}
	return m.local.Classify(ctx, f)
}

// decodeStill reads one of our own JPEGs.
func decodeStill(b []byte) (activity.Frame, error) {
	c, err := jpeg.DecodeConfig(bytes.NewReader(b))
	if err == nil && c.Width*c.Height > maxPixels {
		err = errors.New("too large")
	}
	if err != nil {
		return activity.Frame{}, fmt.Errorf("saved frame: %w", err)
	}
	m, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return activity.Frame{}, fmt.Errorf("saved frame: %w", err)
	}
	y, ok := m.(*image.YCbCr)
	if !ok || y.SubsampleRatio != image.YCbCrSubsampleRatio420 {
		return activity.FrameOf(m)
	}
	return activity.Frame{Image: y, Rect: image.Rect(0, 0, c.Width&^1, c.Height&^1)}, nil
}

// shared lets the sampler and onDemand use one classifier in turns. After
// Close, it only returns errors.
type shared struct {
	mu sync.Mutex
	c  activity.Classifier
}

var errClosed = errors.New("the camera is stopping")

func (s *shared) Classify(ctx context.Context, f activity.Frame) (activity.Result, error) {
	return s.with(func() (activity.Result, error) { return s.c.Classify(ctx, f) })
}

func (s *shared) with(f func() (activity.Result, error)) (activity.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return activity.Result{}, errClosed
	}
	return f()
}

func (s *shared) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.c
	s.c = nil
	if c == nil {
		return nil
	}
	return c.Close()
}

// once is a shared classifier for pictures that are not the screen of this
// moment.
type once struct{ *shared }

func (o once) Classify(ctx context.Context, f activity.Frame) (activity.Result, error) {
	return o.with(func() (activity.Result, error) { return activity.Once(ctx, o.c, f) })
}

// serveArchive puts the archive in front of the camera's other pages: its HTTP
// API and its MCP server. It is only called if there is a token; the camera's
// own user name and password do not open the archive.
func serveArchive(cfg Config, version string, c *onDemand, dev *onvif.Device, in *instruments, next http.Handler) http.Handler {
	links := archive.NewLinks()
	a := archive.Watched(newSavedArchive(cfg, c), in.archiveAsked)
	h := &archive.Handler{Archive: a, MaxClip: cfg.ArchiveMaxClip, Failed: in.archiveFailed}
	m := (&archive.MCP{Version: version, Archive: a, MaxClip: cfg.ArchiveMaxClip, Links: links, Failed: in.archiveFailed}).
		Handler(func(*http.Request) string { return "http" })
	web := onvif.Token{Service: "archive", Secret: cfg.ArchiveToken, User: archive.User}
	// The question is in the body, which HTTP Digest does not protect.
	tool := onvif.Token{Service: "archive", Secret: cfg.ArchiveToken}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		via := func(s string) *http.Request {
			return r.WithContext(archive.WithCaller(r.Context(), archive.Caller{Address: hostOf(r.RemoteAddr), Via: s}))
		}
		switch {
		case r.URL.Path == archive.MCPPath:
			if dev.SignedInWith(w, r, tool) {
				m.ServeHTTP(w, via("mcp"))
			}
		case r.URL.Path == archive.DownloadPath: // has a signature
			links.Download(w, via("link"), func(context.Context, string) (*archive.Handler, error) { return h, nil })
		case strings.HasPrefix(r.URL.Path, archive.Prefix):
			if dev.SignedInWith(w, r, web) {
				h.ServeHTTP(w, via("http"))
			}
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func hostOf(address string) string {
	h, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return h
}

// archiveAsked logs who asked for which time, because that is somebody's
// screen, and counts it.
func (in *instruments) archiveAsked(ctx context.Context, e archive.Event) {
	result := archive.Result(e.Err)
	in.archiveRequest(ctx, e.Operation, e.Via, result)
	span := archive.FormatTime(e.From)
	if e.To != e.From {
		span += " to " + archive.FormatTime(e.To)
	}
	text := fmt.Sprintf("archive: %s for %s over %s: %s", e.Operation, span, e.Via, result)
	who := "everybody"
	if e.User != "" {
		who = fmt.Sprintf("%q", e.User)
	}
	in.log.InfoContext(ctx, text, telemetry.LocalText("%s (of %s, asked by %s)", text, who, e.Address))
}

func (in *instruments) archiveFailed(ctx context.Context, err error) {
	in.log.WarnContext(ctx, fmt.Sprintf("archive: %v", err))
}
