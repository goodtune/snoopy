// Package archive is how saved screens are asked for by time: the files of a
// span, its video as one clip, and the pictures that were classified.
// snoopy-camera serves its own archive, snoopy-hub those of its cameras.
//
// Archive is what there is to ask; Handler offers it over HTTP.
package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Limits that do not depend on the configuration.
const (
	MaxList       = 31 * 24 * time.Hour // longest span of a list
	MaxSegments   = 1000                // in one list
	DefaultFrames = 100
	MaxFrames     = 1000
	// DefaultWithin is how old a frame may be that is asked for by time. A
	// screen that stays the same is not saved again, so that an older one may
	// still be right; how old is for the client to say.
	DefaultWithin = 5 * time.Minute
	MaxWithin     = 24 * time.Hour
)

// Query is a span of time, with From and without To, and whose screen: "" for
// anybody's.
type Query struct {
	From, To time.Time
	User     string
}

// At asks for the newest picture from Time or before, but no older than Within.
type At struct {
	Time   time.Time
	Within time.Duration
	User   string
}

// Segment is a file of saved video.
type Segment struct {
	ID    string    `json:"id"`
	User  string    `json:"user"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Bytes int64     `json:"bytes"`
}

// Segments is a list of files, oldest first.
type Segments struct {
	Segments []Segment `json:"segments"`
	// Next is where to go on if the list was too long.
	Next *time.Time `json:"next,omitempty"`
}

// Frame is a saved picture.
type Frame struct {
	ID    string    `json:"id"`
	User  string    `json:"user"`
	Time  time.Time `json:"time"`
	Bytes int64     `json:"bytes"`
}

// Frames is a list of pictures, oldest first.
type Frames struct {
	Frames []Frame    `json:"frames"`
	Next   *time.Time `json:"next,omitempty"`
}

// Classification is what a model makes of a saved picture now.
type Classification struct {
	User string    `json:"user"`
	Time time.Time `json:"time"` // of the picture
	// Activities has one, or two that share the screen, in the model's order.
	Activities []string `json:"activities"`
	Source     string   `json:"source"` // where the model ran: local or remote
}

// Clip describes a cut of the saved video.
type Clip struct {
	User string `json:"user"`
	// Start and End are what it really covers. It starts with a keyframe, which
	// may be a little earlier than asked for.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// Next is where to go on if the span has more, which did not fit into one
	// film: after a pause, for another user or with another picture size.
	Next  *time.Time `json:"next,omitempty"`
	Bytes int64      `json:"bytes"`
}

// Video is a Clip with its MP4 file. Close it after use.
type Video struct {
	Clip
	io.WriterTo
	io.Closer
}

// Archive answers questions about saved screens. An error that is not an
// *Error is not for the client to see.
type Archive interface {
	Segments(context.Context, Query) (Segments, error)
	Frames(ctx context.Context, q Query, limit int) (Frames, error)
	Frame(context.Context, At) (Frame, []byte, error)
	Classify(context.Context, At) (Classification, error)
	// Clip says what Video would return.
	Clip(context.Context, Query) (Clip, error)
	Video(context.Context, Query) (*Video, error)
}

// Error is an answer that the client should see.
type Error struct {
	Status     int // of HTTP
	Text       string
	RetryAfter time.Duration
	Offline    bool // the camera does not answer
}

func (e *Error) Error() string { return e.Text }

// Errorf returns an *Error.
func Errorf(status int, format string, args ...any) *Error {
	return &Error{Status: status, Text: fmt.Sprintf(format, args...)}
}

// Errors.
var (
	ErrNoVideo = &Error{Status: http.StatusNotFound, Text: "there is no saved video from that time"}
	ErrNoFrame = &Error{Status: http.StatusNotFound, Text: "there is no saved frame from that time; a screen that does not change is saved only once, so an earlier one may still show it"}
)

// Result names how a request went, for the metrics.
func Result(err error) string {
	e, ok := errors.AsType[*Error](err)
	switch {
	case err == nil:
		return "ok"
	case !ok:
		return "error"
	case e.Offline:
		return "offline"
	case e.Status == http.StatusNotFound:
		return "not_found"
	case e.Status == http.StatusBadRequest:
		return "invalid"
	case e.Status == http.StatusForbidden, e.Status == http.StatusTooManyRequests, e.Status == http.StatusServiceUnavailable:
		return "refused"
	}
	return "error"
}

// Layout is how times are written: RFC 3339 in UTC, to the millisecond.
const Layout = "2006-01-02T15:04:05.000Z"

// FormatTime writes a time.
func FormatTime(t time.Time) string { return t.UTC().Format(Layout) }

var (
	earliest = time.Date(1970, 1, 2, 0, 0, 0, 0, time.UTC)
	latest   = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
)

// ParseTime reads a time that a client wrote. name is what to call it in an
// error.
func ParseTime(name, s string) (time.Time, error) {
	const form = "must be a time as in RFC 3339, with its time zone: 2027-03-05T16:02:00Z or 2027-03-05T17:02:00+01:00"
	if s == "" {
		return time.Time{}, Errorf(http.StatusBadRequest, "%s is missing; it %s", name, form)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Before(earliest) || t.After(latest) {
		return time.Time{}, Errorf(http.StatusBadRequest, "%s %s", name, form)
	}
	return t.UTC(), nil
}

// maxUser is the length of a user name on Linux.
const maxUser = 256

// NewQuery checks a span of at most longest.
func NewQuery(from, to, user string, longest time.Duration) (Query, error) {
	q := Query{User: user}
	var err error
	if q.From, err = ParseTime("from", from); err != nil {
		return q, err
	}
	if q.To, err = ParseTime("to", to); err != nil {
		return q, err
	}
	switch {
	case !q.From.Before(q.To):
		return q, Errorf(http.StatusBadRequest, "from must be before to")
	case q.To.Sub(q.From) > longest:
		return q, tooLong(longest)
	}
	return q, checkUser(user)
}

func tooLong(longest time.Duration) error {
	return Errorf(http.StatusBadRequest, "from and to must be at most %s apart", Duration(longest))
}

// NewAt checks a question for one frame. within may be empty.
func NewAt(at, within, user string) (At, error) {
	a := At{Within: DefaultWithin, User: user}
	var err error
	if a.Time, err = ParseTime("at", at); err != nil {
		return a, err
	}
	if within != "" {
		if a.Within, err = time.ParseDuration(within); err != nil || a.Within < 0 || a.Within > MaxWithin {
			return a, Errorf(http.StatusBadRequest, "within must be a duration from 0s to %s, such as 5m", Duration(MaxWithin))
		}
	}
	return a, checkUser(user)
}

func checkUser(user string) error {
	if len(user) > maxUser {
		return Errorf(http.StatusBadRequest, "user is too long")
	}
	return nil
}

// Duration writes a long duration for a person: "1h", not "1h0m0s".
func Duration(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0 && d > 24*time.Hour:
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

// Moment returns a pointer for a Next, or nil for the zero time.
func Moment(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}
