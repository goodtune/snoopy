package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Limits for what a camera answers.
const (
	maxAnswer = 4 << 20
	maxFrame  = 16 << 20
)

// Client asks a camera over HTTP. What it answers comes from the network: it
// is checked, and only its known parts are passed on.
type Client struct {
	Name string // of the camera, for errors
	// URL returns the address of a path at the camera.
	URL func(path string) string
	// HTTP signs in, and does not follow redirects.
	HTTP *http.Client
}

var _ Archive = (*Client)(nil)

func (c *Client) do(ctx context.Context, method, page string, v url.Values) (*http.Response, error) {
	for k := range v {
		if v.Get(k) == "" {
			v.Del(k)
		}
	}
	r, err := http.NewRequestWithContext(ctx, method, c.URL(Prefix+page)+"?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ctx.Err()
		}
		return nil, offline(c.Name)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, c.refused(resp)
}

// refused says why a camera did not answer.
func (c *Client) refused(resp *http.Response) error {
	status := resp.StatusCode
	switch status {
	case http.StatusUnauthorized:
		return Errorf(http.StatusForbidden, "%s does not accept the token that this server has for its archive, or its archive is turned off", c.Name)
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable:
	default:
		status = http.StatusBadGateway
	}
	var e struct{ Error string }
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = json.Unmarshal(b, &e) // empty for HEAD
	text := plain(e.Error)
	if text == "" {
		text = map[int]string{
			http.StatusBadRequest:         "it does not give out as much at once; ask for a shorter span",
			http.StatusNotFound:           "it has nothing saved from that time",
			http.StatusServiceUnavailable: "it is busy; try again",
		}[status]
	}
	if text == "" {
		text = "it answered with status " + strconv.Itoa(resp.StatusCode)
	}
	out := Errorf(status, "%s: %s", c.Name, text)
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 && s <= 3600 {
		out.RetryAfter = time.Duration(s) * time.Second
	}
	return out
}

// plain makes a text from the network fit to pass on: short and on one line.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) && r != unicode.ReplacementChar {
			return r
		}
		return -1
	}, s)
	if r := []rune(s); len(r) > 300 {
		return string(r[:300])
	}
	return s
}

func (c *Client) bad(what string) error {
	return Errorf(http.StatusBadGateway, "%s answered with something that is not %s", c.Name, what)
}

func (c *Client) json(ctx context.Context, page string, v url.Values, out any) error {
	resp, err := c.do(ctx, http.MethodGet, page, v)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return offline(c.Name)
	}
	if len(b) > maxAnswer || json.Unmarshal(b, out) != nil {
		return c.bad("a list")
	}
	return nil
}

func (q Query) values() url.Values {
	return url.Values{"from": {FormatTime(q.From)}, "to": {FormatTime(q.To)}, "user": {q.User}}
}

func (a At) values() url.Values {
	return url.Values{"at": {FormatTime(a.Time)}, "within": {a.Within.String()}, "user": {a.User}}
}

// Segments implements Archive.
func (c *Client) Segments(ctx context.Context, q Query) (Segments, error) {
	var out Segments
	err := c.json(ctx, "segments", q.values(), &out)
	if err == nil && len(out.Segments) > MaxSegments {
		err = c.bad("a list")
	}
	if err != nil {
		return Segments{}, err
	}
	for i := range out.Segments {
		s := &out.Segments[i]
		s.ID, s.User = plain(s.ID), plain(s.User)
	}
	return out, nil
}

// Frames implements Archive.
func (c *Client) Frames(ctx context.Context, q Query, limit int) (Frames, error) {
	v := q.values()
	v.Set("limit", strconv.Itoa(limit))
	var out Frames
	err := c.json(ctx, "frames", v, &out)
	if err == nil && len(out.Frames) > limit {
		err = c.bad("a list")
	}
	if err != nil {
		return Frames{}, err
	}
	for i := range out.Frames {
		f := &out.Frames[i]
		f.ID, f.User = plain(f.ID), plain(f.User)
	}
	return out, nil
}

// Frame implements Archive.
func (c *Client) Frame(ctx context.Context, a At) (Frame, []byte, error) {
	resp, err := c.do(ctx, http.MethodGet, "frame", a.values())
	if err != nil {
		return Frame{}, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	at, err := ParseTime("time", resp.Header.Get(HeaderTime))
	if err != nil {
		return Frame{}, nil, c.bad("a frame")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame+1))
	if err != nil {
		return Frame{}, nil, offline(c.Name)
	}
	if len(b) > maxFrame || !bytes.HasPrefix(b, []byte{0xFF, 0xD8}) {
		return Frame{}, nil, c.bad("a frame")
	}
	return Frame{ID: plain(resp.Header.Get(HeaderID)), User: plain(resp.Header.Get(HeaderUser)), Time: at, Bytes: int64(len(b))}, b, nil
}

// Classify implements Archive.
func (c *Client) Classify(ctx context.Context, a At) (Classification, error) {
	var out Classification
	if err := c.json(ctx, "classification", a.values(), &out); err != nil {
		return Classification{}, err
	}
	if len(out.Activities) > 16 || out.Time.IsZero() {
		return Classification{}, c.bad("a classification")
	}
	out.User, out.Source = plain(out.User), plain(out.Source)
	for i, s := range out.Activities {
		out.Activities[i] = plain(s)
	}
	return out, nil
}

func (c *Client) clip(resp *http.Response) (Clip, error) {
	var (
		out  = Clip{User: resp.Header.Get(HeaderUser), Bytes: resp.ContentLength}
		errs [3]error
	)
	out.Start, errs[0] = ParseTime("start", resp.Header.Get(HeaderStart))
	out.End, errs[1] = ParseTime("end", resp.Header.Get(HeaderEnd))
	if s := resp.Header.Get(HeaderNext); s != "" {
		var next time.Time
		next, errs[2] = ParseTime("next", s)
		out.Next = &next
	}
	// The user becomes part of a file name.
	safe := !strings.ContainsFunc(out.User, func(r rune) bool { return r < ' ' || r > '~' || strings.ContainsRune(`"\/;%`, r) })
	if errors.Join(errs[:]...) != nil || out.Bytes <= 0 || !out.Start.Before(out.End) || !safe || checkUser(out.User) != nil {
		return Clip{}, c.bad("a video")
	}
	return out, nil
}

// Clip implements Archive.
func (c *Client) Clip(ctx context.Context, q Query) (Clip, error) {
	resp, err := c.do(ctx, http.MethodHead, "video", q.values())
	if err != nil {
		return Clip{}, err
	}
	_ = resp.Body.Close()
	return c.clip(resp)
}

// Video implements Archive.
func (c *Client) Video(ctx context.Context, q Query) (*Video, error) {
	resp, err := c.do(ctx, http.MethodGet, "video", q.values())
	if err != nil {
		return nil, err
	}
	out, err := c.clip(resp)
	if err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return &Video{Clip: out, WriterTo: body{resp.Body, c.Name}, Closer: resp.Body}, nil
}

type body struct {
	io.Reader
	name string
}

func (b body) WriteTo(w io.Writer) (int64, error) {
	n, err := io.Copy(w, b.Reader) // the HTTP client knows if it is too short
	if err != nil {
		err = fmt.Errorf("the video from %q ended early: %w", b.name, err)
	}
	return n, err
}
