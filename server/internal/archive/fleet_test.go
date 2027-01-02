package archive_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"snoopy/internal/archive"
	"snoopy/internal/archive/archivetest"
)

// remote returns a client for a served over HTTP.
func remote(t *testing.T, h http.Handler) *archive.Client {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return &archive.Client{Name: "desk", URL: func(p string) string { return s.URL + p }, HTTP: s.Client()}
}

func TestClient(t *testing.T) {
	a := &archivetest.Archive{}
	c := remote(t, &archive.Handler{Archive: a, MaxClip: time.Hour})
	ctx := t.Context()
	q := archive.Query{From: archivetest.Start, To: archivetest.Start.Add(time.Hour), User: "alex"}
	at := archive.At{Time: archivetest.Start, Within: time.Minute, User: "alex"}
	same := func(what string, got, want any, err error) {
		t.Helper()
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		if err != nil || string(g) != string(w) {
			t.Errorf("%s: %s, %v; want %s", what, g, err, w)
		}
	}
	direct := &archivetest.Archive{}
	s, err := c.Segments(ctx, q)
	want, _ := direct.Segments(ctx, q)
	same("segments", s, want, err)
	f, err := c.Frames(ctx, q, 3)
	wantF, _ := direct.Frames(ctx, q, 3)
	same("frames", f, wantF, err)
	one, b, err := c.Frame(ctx, at)
	same("frame", one, archivetest.Frame, err)
	if string(b) != archivetest.JPEG {
		t.Errorf("picture: %q", b)
	}
	k, err := c.Classify(ctx, at)
	wantK, _ := direct.Classify(ctx, at)
	same("classification", k, wantK, err)
	clip, err := c.Clip(ctx, q)
	wantC, _ := direct.Clip(ctx, q)
	same("clip", clip, wantC, err)
	v, err := c.Video(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	var film strings.Builder
	if _, err := v.WriteTo(&film); err != nil || film.String() != archivetest.Video || v.Close() != nil {
		t.Errorf("video: %q, %v", film.String(), err)
	}
	same("video", v.Clip, wantC, nil)
	for _, asked := range a.Asked {
		if !strings.HasSuffix(asked, " alex") {
			t.Errorf("asked: %s", asked)
		}
	}

	a.Err = archive.ErrNoFrame
	if _, _, err := c.Frame(ctx, at); archive.Result(err) != "not_found" || !strings.HasPrefix(err.Error(), "desk: there is no saved frame") {
		t.Errorf("%v", err)
	}
	a.Err = &archive.Error{Status: http.StatusTooManyRequests, Text: "slow", RetryAfter: 7 * time.Second}
	if _, err := c.Classify(ctx, at); archive.Result(err) != "refused" || err.(*archive.Error).RetryAfter != 7*time.Second { //nolint:errorlint // made there
		t.Errorf("%v", err)
	}
	a.Err = archive.ErrNoVideo
	if _, err := c.Clip(ctx, q); archive.Result(err) != "not_found" || err.Error() != "desk: it has nothing saved from that time" {
		t.Errorf("%v", err)
	}
	q.To = q.To.Add(time.Hour)
	if _, err := c.Clip(ctx, q); archive.Result(err) != "invalid" || !strings.Contains(err.Error(), "shorter") {
		t.Errorf("%v", err)
	}
}

// TestBadCamera: what a camera answers is not to be trusted.
func TestBadCamera(t *testing.T) {
	q := archive.Query{From: archivetest.Start, To: archivetest.Start.Add(time.Hour)}
	video := func(change func(http.Header)) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			h := w.Header()
			h.Set(archive.HeaderStart, "2027-03-05T16:00:00Z")
			h.Set(archive.HeaderEnd, "2027-03-05T17:00:00Z")
			h.Set(archive.HeaderUser, "alex")
			h.Set("Content-Length", "5")
			change(h)
			_, _ = io.WriteString(w, "video")
		}
	}
	if _, err := remote(t, video(func(http.Header) {})).Clip(t.Context(), q); err != nil {
		t.Errorf("a good one: %v", err)
	}
	for what, h := range map[string]http.HandlerFunc{
		"no times":    video(func(h http.Header) { h.Del(archive.HeaderStart) }),
		"wrong times": video(func(h http.Header) { h.Set(archive.HeaderEnd, "2026-03-05T17:00:00Z") }),
		"a bad next":  video(func(h http.Header) { h.Set(archive.HeaderNext, "later") }),
		"a bad user":  video(func(h http.Header) { h.Set(archive.HeaderUser, `a"; filename="x.exe`) }),
		"a redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://elsewhere.invalid/", http.StatusFound)
		},
		"not a camera": func(http.ResponseWriter, *http.Request) {},
	} {
		c := remote(t, h)
		c.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if _, err := c.Clip(t.Context(), q); archive.Result(err) != "error" {
			t.Errorf("%s: %v", what, err)
		}
		if v, err := c.Video(t.Context(), q); archive.Result(err) != "error" {
			t.Errorf("%s: %v, %v", what, v, err)
		}
	}
	says := func(status int, text string) *archive.Client {
		return remote(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = io.WriteString(w, text) }))
	}
	if _, err := says(200, "<html>").Segments(t.Context(), q); archive.Result(err) != "error" {
		t.Errorf("%v", err)
	}
	if _, err := says(200, strings.Repeat(" ", 5<<20)+"{}").Segments(t.Context(), q); archive.Result(err) != "error" {
		t.Errorf("a long answer: %v", err)
	}
	if _, _, err := says(200, "GIF").Frame(t.Context(), archive.At{Time: q.From}); archive.Result(err) != "error" {
		t.Errorf("%v", err)
	}
	if _, err := says(400, `{"error":"a\nb\u001b[31m`+strings.Repeat("x", 1000)+`"}`).Segments(t.Context(), q); err == nil || strings.ContainsAny(err.Error(), "\n\x1b") || len(err.Error()) > 320 {
		t.Errorf("%q", err)
	}
	if _, err := says(401, "").Segments(t.Context(), q); archive.Result(err) != "refused" || !strings.Contains(err.Error(), "token") {
		t.Errorf("%v", err)
	}
	gone := says(200, "")
	gone.HTTP = &http.Client{Transport: nobody{}}
	if _, err := gone.Segments(t.Context(), q); !archive.Offline(err) || archive.Result(err) != "offline" || strings.Contains(err.Error(), "192.0.2") {
		t.Errorf("%v", err)
	}
}

type nobody struct{}

func (nobody) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, io.ErrUnexpectedEOF
}

func fleet(t *testing.T, cameras ...archive.Camera) *mcp.ClientSession {
	t.Helper()
	m := &archive.MCP{Cameras: func() []archive.Camera { return cameras }, MaxClip: time.Hour, Links: archive.NewLinks(), Failed: func(_ context.Context, err error) { t.Errorf("failed: %v", err) }}
	s := httptest.NewServer(m.Handler(func(*http.Request) string { return "https" }))
	t.Cleanup(s.Close)
	c, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: s.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestFleet(t *testing.T) {
	desk, gone, broken := &archivetest.Archive{}, &archivetest.Archive{}, &archivetest.Archive{Err: archive.Errorf(503, "busy")}
	c := fleet(t,
		archive.Camera{ID: "desk-1", Name: "desk", Version: "0.9", Online: true, Archive: desk},
		archive.Camera{ID: "gone-1", Name: "gone", Archive: gone},
		archive.Camera{ID: "none-1", Name: "none", Online: true},
		archive.Camera{ID: "busy-1", Name: "busy", Online: true, Archive: broken},
	)
	if l, err := c.ListTools(t.Context(), nil); err != nil || len(l.Tools) != 6 {
		t.Errorf("%+v, %v", l, err)
	}
	if got := textOf(call(t, c, "list_cameras", nil)); got != `{"cameras":[{"camera":"desk-1","camera_name":"desk","status":"ok","version":"0.9"},{"camera":"gone-1","camera_name":"gone","status":"offline"},`+
		`{"camera":"none-1","camera_name":"none","status":"no_token"},{"camera":"busy-1","camera_name":"busy","status":"ok"}]}` {
		t.Errorf("list_cameras: %s", got)
	}
	statuses := func(r *mcp.CallToolResult) string {
		var out struct {
			Cameras []struct {
				Name     string `json:"camera_name"`
				Status   string
				Segments []archive.Segment
				Frames   []archive.Frame
			}
		}
		if err := json.Unmarshal([]byte(textOf(r)), &out); err != nil || r.IsError {
			t.Fatalf("%s: %v", textOf(r), err)
		}
		var s []string
		for _, c := range out.Cameras {
			if n := len(c.Segments) + len(c.Frames); (c.Status == "ok") != (n == 1) {
				t.Errorf("%s is %s with %d", c.Name, c.Status, n)
			}
			s = append(s, c.Name+"="+c.Status)
		}
		return strings.Join(s, " ")
	}
	for _, tool := range []string{"list_segments", "list_frames"} {
		if got := statuses(call(t, c, tool, anHour)); got != "desk=ok gone=offline none=no_token busy=error" {
			t.Errorf("%s: %s", tool, got)
		}
		if got := statuses(call(t, c, tool, with(anHour, "camera", "DESK"))); got != "desk=ok" {
			t.Errorf("%s of one: %s", tool, got)
		}
		if got := statuses(call(t, c, tool, with(anHour, "camera", "gone-1"))); got != "gone=offline" {
			t.Errorf("%s of one that is off: %s", tool, got)
		}
		if r := call(t, c, tool, with(anHour, "from", "yesterday")); !r.IsError {
			t.Errorf("%s: %s", tool, textOf(r))
		}
	}
	for camera, want := range map[string]string{
		"": "say which camera", "gone": "offline", "none": "no token", "other": "there are: desk (desk-1)", "busy": "busy",
	} {
		if r := call(t, c, "get_frame", with(aTime, "camera", camera)); !r.IsError || !strings.Contains(textOf(r), want) {
			t.Errorf("get_frame of %q: %s", camera, textOf(r))
		}
	}
	r := call(t, c, "get_frame", with(aTime, "camera", "desk"))
	if i, ok := r.Content[len(r.Content)-1].(*mcp.ImageContent); !ok || string(i.Data) != archivetest.JPEG || !strings.Contains(textOf(r), `"camera":"desk-1"`) || !strings.Contains(textOf(r), `"user":"alex"`) {
		t.Errorf("get_frame: %+v", r)
	}
	if got := textOf(call(t, c, "classify_frame", with(aTime, "camera", "desk"))); !strings.Contains(got, `"activities":["software_development","gaming"]`) || !strings.Contains(got, `"camera_name":"desk"`) {
		t.Errorf("classify_frame: %s", got)
	}
	if got := textOf(call(t, c, "get_video", with(anHour, "camera", "desk"))); !strings.Contains(got, `"url":"https://`) || !strings.Contains(got, `camera=desk-1`) {
		t.Errorf("get_video: %s", got)
	}
	if len(gone.Asked) != 0 {
		t.Errorf("one that is off was asked: %v", gone.Asked)
	}
}

func TestFleetNames(t *testing.T) {
	a := &archivetest.Archive{}
	c := fleet(t, archive.Camera{ID: "a-1", Name: "pc", Online: true, Archive: a}, archive.Camera{ID: "pc-2", Name: "pc", Online: true, Archive: a})
	if r := call(t, c, "get_frame", with(aTime, "camera", "pc")); !r.IsError || !strings.Contains(textOf(r), "pc (a-1), pc (pc-2)") {
		t.Errorf("%s", textOf(r))
	}
	if r := call(t, c, "get_frame", with(aTime, "camera", "pc-2")); r.IsError {
		t.Errorf("%s", textOf(r))
	}
	// Only one can be asked, so nobody has to say which.
	c = fleet(t, archive.Camera{ID: "a-1", Name: "pc", Online: true, Archive: a}, archive.Camera{ID: "b-1", Name: "tv", Online: true})
	if r := call(t, c, "get_frame", aTime); r.IsError {
		t.Errorf("%s", textOf(r))
	}
}
