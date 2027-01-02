package archive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Prefix is where Handler answers.
const Prefix = "/archive/"

// Headers of the answers that are not JSON.
const (
	HeaderStart = "X-Snoopy-Start"
	HeaderEnd   = "X-Snoopy-End"
	HeaderNext  = "X-Snoopy-Next"
	HeaderTime  = "X-Snoopy-Time"
	HeaderUser  = "X-Snoopy-User"
	HeaderID    = "X-Snoopy-Id"
)

const (
	// writeEvery is how long a client may take for each piece of a video, and
	// downloadTime for all of it.
	writeEvery   = 30 * time.Second
	downloadTime = 30 * time.Minute
	pieceSize    = 256 << 10
	// lead is what a clip may be longer than what was asked for, because of
	// keyframes: whoever asks for a clip with the times of its description
	// must get it.
	lead = 10 * time.Second
)

// Handler serves an Archive over HTTP, read-only. Whoever mounts it checks
// who is asking.
type Handler struct {
	Archive Archive
	// MaxClip is the longest span of video.
	MaxClip time.Duration
	// Failed is told about an error that the client does not get to see.
	Failed func(context.Context, error)
}

// Routes are the paths that Handler knows.
var Routes = []string{Prefix + "segments", Prefix + "video", Prefix + "frames", Prefix + "frame", Prefix + "classification"}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	Private(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		WriteError(w, Errorf(http.StatusMethodNotAllowed, "the archive can only be read"))
		return
	}
	// A browser that is signed in must not be made to ask by another site.
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" && s != "none" {
		WriteError(w, Errorf(http.StatusForbidden, "not for other web sites"))
		return
	}
	// The server's limit for reading a request would end a long answer.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	if err := h.serve(w, r); err != nil {
		h.fail(r.Context(), w, err)
	}
}

// fail answers with what is wrong. h may be nil.
func (h *Handler) fail(ctx context.Context, w http.ResponseWriter, err error) {
	e, ok := errors.AsType[*Error](err)
	if !ok {
		if ctx.Err() != nil {
			return // the client went away
		}
		if h != nil {
			h.Failed(ctx, err)
		}
		e = Errorf(http.StatusInternalServerError, "the archive could not be read; the log on that computer says why")
	}
	WriteError(w, e)
}

// Private marks an answer as nobody else's.
func Private(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// WriteError answers with {"error": "..."}.
func WriteError(w http.ResponseWriter, e *Error) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}
	writeJSON(w, e.Status, map[string]string{"error": e.Text})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// params reads the query. Each name is known and given once: a filter with a
// typing error must not show more than was meant.
func params(r *http.Request, names ...string) (map[string]string, error) {
	all, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, Errorf(http.StatusBadRequest, "the query cannot be read")
	}
	out := map[string]string{}
	for _, n := range names {
		if v := all[n]; len(v) > 1 {
			return nil, Errorf(http.StatusBadRequest, "%s is given more than once", n)
		} else if len(v) == 1 {
			out[n] = v[0]
			// The plus sign of a time zone that was not escaped.
			if n == "from" || n == "to" || n == "at" {
				out[n] = strings.ReplaceAll(v[0], " ", "+")
			}
		}
		delete(all, n)
	}
	if len(all) > 0 {
		return nil, Errorf(http.StatusBadRequest, "unknown parameter; there are: %s", strings.Join(names, ", "))
	}
	return out, nil
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	span := func(longest time.Duration, more ...string) (Query, map[string]string, error) {
		p, err := params(r, append([]string{"from", "to", "user"}, more...)...)
		if err != nil {
			return Query{}, nil, err
		}
		q, err := NewQuery(p["from"], p["to"], p["user"], longest)
		return q, p, err
	}
	at := func() (At, error) {
		p, err := params(r, "at", "user", "within")
		if err != nil {
			return At{}, err
		}
		return NewAt(p["at"], p["within"], p["user"])
	}
	switch r.URL.Path {
	case Prefix + "segments":
		q, _, err := span(MaxList)
		if err != nil {
			return err
		}
		s, err := h.Archive.Segments(ctx, q)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, s)
	case Prefix + "frames":
		q, p, err := span(MaxList, "limit")
		if err != nil {
			return err
		}
		limit, err := Limit(p["limit"])
		if err != nil {
			return err
		}
		f, err := h.Archive.Frames(ctx, q, limit)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, f)
	case Prefix + "frame":
		a, err := at()
		if err != nil {
			return err
		}
		f, b, err := h.Archive.Frame(ctx, a)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set(HeaderTime, FormatTime(f.Time))
		w.Header().Set(HeaderID, f.ID)
		w.Header().Set(HeaderUser, f.User)
		_, _ = w.Write(b)
	case Prefix + "classification":
		a, err := at()
		if err != nil {
			return err
		}
		if r.Method != http.MethodGet { // it may cost money
			return Errorf(http.StatusMethodNotAllowed, "use GET")
		}
		c, err := h.Archive.Classify(ctx, a)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, c)
	case Prefix + "video":
		q, _, err := span(MaxList)
		if err != nil {
			return err
		}
		if q.To.Sub(q.From) > h.MaxClip+lead {
			return tooLong(h.MaxClip)
		}
		return h.ServeVideo(w, r, q)
	default:
		return Errorf(http.StatusNotFound, "there is no such page")
	}
	return nil
}

// Limit reads the number of frames to list.
func Limit(s string) (int, error) {
	if s == "" {
		return DefaultFrames, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > MaxFrames {
		return 0, Errorf(http.StatusBadRequest, "limit must be from 1 to %d", MaxFrames)
	}
	return n, nil
}

// ServeVideo answers with the clip for q, or with only its headers for HEAD.
func (h *Handler) ServeVideo(w http.ResponseWriter, r *http.Request, q Query) error {
	if r.Method == http.MethodHead {
		c, err := h.Archive.Clip(r.Context(), q)
		if err != nil {
			return err
		}
		clipHeaders(w, c)
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), downloadTime)
	defer cancel()
	v, err := h.Archive.Video(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = v.Close() }()
	clipHeaders(w, v.Clip)
	out := &patient{ctx: ctx, w: w, rc: http.NewResponseController(w)}
	if _, err := v.WriteTo(out); err != nil {
		if out.err == nil { // it is not the client's fault
			h.Failed(ctx, err)
		}
		// Half a film must not look like all of it.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func clipHeaders(w http.ResponseWriter, c Clip) {
	h := w.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("Content-Length", strconv.FormatInt(c.Bytes, 10))
	h.Set("Content-Disposition", `inline; filename="`+c.Start.UTC().Format("2006-01-02T15-04-05Z")+"_"+c.User+`.mp4"`)
	h.Set(HeaderStart, FormatTime(c.Start))
	h.Set(HeaderEnd, FormatTime(c.End))
	h.Set(HeaderUser, c.User)
	if c.Next != nil {
		h.Set(HeaderNext, FormatTime(*c.Next))
	}
}

// patient writes for as long as the client keeps reading, and no longer than
// its context.
type patient struct {
	ctx context.Context //nolint:containedctx // lives for one request
	w   io.Writer
	rc  *http.ResponseController
	err error
}

func (p *patient) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		if p.err = p.ctx.Err(); p.err != nil {
			return total, p.err
		}
		_ = p.rc.SetWriteDeadline(time.Now().Add(writeEvery))
		n, err := p.w.Write(b[:min(len(b), pieceSize)])
		total += n
		if p.err = err; err != nil {
			return total, err
		}
		b = b[n:]
	}
	return total, nil
}
