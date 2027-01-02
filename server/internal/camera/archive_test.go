package camera

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/archive"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/onvif"
	"snoopy/internal/digest"
	"snoopy/internal/telemetry/telemetrytest"
)

const testToken = "correct-horse-battery-staple"

func TestArchiveSettings(t *testing.T) {
	c, err := ParseConfig(envOf(signIn), nil, io.Discard)
	if err != nil || c.ArchiveToken != "" || c.ArchiveMaxClip != time.Hour || c.ArchiveClassifyLimit != 10 {
		t.Errorf("by default: %+v, %v", c, err)
	}
	with := func(k, v string) map[string]string {
		env := map[string]string{"SNOOPY_CAMERA_" + k: v}
		for k, v := range signIn {
			if _, ok := env[k]; !ok {
				env[k] = v
			}
		}
		return env
	}
	if c, err := ParseConfig(envOf(with("ARCHIVE_TOKEN", " "+testToken+"\n")), nil, io.Discard); err != nil || c.ArchiveToken != testToken {
		t.Errorf("token: %q, %v", c.ArchiveToken, err)
	}
	for _, bad := range [][2]string{{"ARCHIVE_TOKEN", "hunter3"}, {"ARCHIVE_TOKEN", testToken + " x"}, {"ARCHIVE_MAX_CLIP", "1s"}, {"ARCHIVE_CLASSIFY_LIMIT", "-1"}, {"FRAMES_DIR", "frames"}, {"FRAMES_DAYS", "-1"}} {
		if _, err := ParseConfig(envOf(with(bad[0], bad[1])), nil, io.Discard); err == nil || strings.Contains(err.Error(), "hunter3") || strings.Contains(err.Error(), testToken) {
			t.Errorf("%v: %v", bad, err)
		}
	}
	same := with("ARCHIVE_TOKEN", testToken)
	same["SNOOPY_CAMERA_PASSWORD"] = testToken
	if _, err := ParseConfig(envOf(same), nil, io.Discard); err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("the same as the password: %v", err)
	}
	var help bytes.Buffer
	_, _ = ParseConfig(envOf(with("ARCHIVE_TOKEN", testToken)), []string{"-help"}, &help)
	if strings.Contains(help.String(), testToken) {
		t.Error("the token is in the help")
	}
}

// oneAnswer is a model with one answer.
type oneAnswer struct {
	r     activity.Result
	err   error
	asked func(activity.Frame)
}

func (f oneAnswer) Classify(_ context.Context, p activity.Frame) (activity.Result, error) {
	if f.asked != nil {
		f.asked(p)
	}
	return f.r, f.err
}
func (oneAnswer) Close() error { return nil }

// archiveCamera serves the archive of a camera that has saved 90 seconds of
// video from 16:00:00 UTC in files of a minute, and two frames.
func archiveCamera(t *testing.T, token string, c *onDemand) (base string, rec *telemetrytest.Recorder, start time.Time) {
	t.Helper()
	in, rec := watched(t)
	cfg := testConfig(t)
	cfg.ArchiveToken, cfg.VideoDir, cfg.VideoSegment, cfg.VideoDays = token, filepath.Join(t.TempDir(), "video"), time.Minute, 0
	start = time.Date(2027, 3, 5, 16, 0, 0, 0, time.UTC)
	s, err := newStore(cfg, func() {}, in)
	if err != nil {
		t.Fatal(err)
	}
	s.freeBytes = func(string) (uint64, error) { return 1 << 40, nil }
	at := start
	for _, au := range encoded(t, "90") {
		s.frame(saveFrame{au, at.In(time.Local), "alex"})
		at = at.Add(200 * time.Millisecond)
	}
	s.close(at)
	if err := filepath.WalkDir(cfg.VideoDir, func(p string, _ os.DirEntry, _ error) error { return os.Chtimes(p, at, at) }); err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(cfg.FramesDir, "2027-03-05")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, newCanvas(321, 181), nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"16-00-05.000Z_alex.jpg", "16-00-20.500Z_alex.jpg"} {
		if err := os.WriteFile(filepath.Join(day, name), b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dev := &onvif.Device{
		User: "viewer", Password: "hunter2", HTTPPort: freePort(t),
		H264Profile: func() string { return "High" },
		Snapshot:    func() ([]byte, error) { return []byte("jpeg"), nil },
		Web:         newWebAPI(func() ([]byte, error) { return []byte("jpeg"), nil }, in),
		Log:         in.log, OnRequest: in.onvifRequest, OnAuthFailed: in.authFailed, Wrap: in.http,
	}
	if token != "" {
		dev.Wrap = func(h http.Handler) http.Handler { return in.http(serveArchive(cfg, "test", c, dev, in, h)) }
	}
	dev.Init()
	l, err := dev.Listen("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = dev.Serve(ctx, l) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	return "http://" + l.Addr().String(), rec, start
}

func as(user, password string) http.RoundTripper {
	return &digest.Transport{Base: http.DefaultTransport, Login: func(string) (string, string, bool) { return user, password, true }}
}

func fetch(t *testing.T, rt http.RoundTripper, method, address string, header ...string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	r, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r, b
}

func archiveSpan(from, to time.Time) string {
	return "?from=" + archive.FormatTime(from) + "&to=" + archive.FormatTime(to)
}

func TestArchiveNeedsItsToken(t *testing.T) {
	base, rec, start := archiveCamera(t, testToken, newOnDemand(10))
	plain := http.DefaultTransport
	for _, p := range archive.Routes {
		p += archiveSpan(start, start.Add(time.Minute))
		for what, r := range map[string]struct {
			rt     http.RoundTripper
			header []string
		}{
			"nothing":                      {plain, nil},
			"a wrong token":                {plain, []string{"Authorization", "Bearer " + testToken + "x"}},
			"an empty token":               {plain, []string{"Authorization", "Bearer "}},
			"the camera's password":        {plain, []string{"Authorization", "Bearer hunter2"}},
			"the token without its scheme": {plain, []string{"Authorization", testToken}},
			"Basic":                        {plain, []string{"Authorization", "Basic YXJjaGl2ZTpjb3JyZWN0LWhvcnNlLWJhdHRlcnktc3RhcGxl"}},
			"the camera's login":           {as("viewer", "hunter2"), nil},
			"the camera's user, the token": {as("viewer", testToken), nil},
			"Digest with a wrong token":    {as(archive.User, testToken+"x"), nil},
		} {
			got, body := fetch(t, r.rt, http.MethodGet, base+p, r.header...)
			if got.StatusCode != http.StatusUnauthorized || strings.TrimSpace(string(body)) != "unauthorized" {
				t.Errorf("%s with %s: %s %s", p, what, got.Status, body)
			}
			if h := got.Header.Values("WWW-Authenticate"); len(h) != 2 || !strings.HasPrefix(h[0], "Digest ") || !strings.HasPrefix(h[1], "Bearer ") {
				t.Errorf("challenge: %q", h)
			}
		}
	}
	if n, _ := rec.Value("snoopy.camera.auth.failures", attribute.String("service", "archive")); n == 0 {
		t.Error("wrong tokens are not counted")
	}
	if _, asked := rec.Value("snoopy.camera.archive.requests"); asked {
		t.Error("the archive was asked")
	}
	if got := rec.Logs("to the archive"); len(got) != 1 {
		t.Errorf("%d lines about wrong tokens", len(got))
	}
	// The token opens the archive, and nothing else.
	segments := "/archive/segments" + archiveSpan(start, start.Add(time.Minute))
	for _, c := range []struct {
		rt     http.RoundTripper
		header []string
	}{{plain, []string{"Authorization", "Bearer " + testToken}}, {plain, []string{"Authorization", "bearer  " + testToken}}, {as(archive.User, testToken), nil}} {
		if r, body := fetch(t, c.rt, http.MethodGet, base+segments, c.header...); r.StatusCode != http.StatusOK {
			t.Errorf("with the token: %s %s", r.Status, body)
		}
		for _, p := range []string{"/images/waiting.jpg", "/onvif/snapshot.jpg"} {
			if r, _ := fetch(t, c.rt, http.MethodGet, base+p, c.header...); r.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s with the archive's token: %s", p, r.Status)
			}
		}
	}
	if got := rec.Logs(testToken); len(got) != 0 {
		t.Errorf("the token is in the log: %+v", got)
	}
}

func TestNoArchiveWithoutAToken(t *testing.T) {
	base, _, start := archiveCamera(t, "", nil)
	p := base + "/archive/segments" + archiveSpan(start, start.Add(time.Minute))
	if r, _ := fetch(t, http.DefaultTransport, http.MethodGet, p); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous: %s", r.Status)
	}
	if r, _ := fetch(t, http.DefaultTransport, http.MethodGet, p, "Authorization", "Bearer "); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("an empty token: %s", r.Status)
	}
	if r, _ := fetch(t, as("viewer", "hunter2"), http.MethodGet, p); r.StatusCode != http.StatusNotFound {
		t.Errorf("signed in to the camera: %s", r.Status)
	}
}

func TestArchiveOverHTTP(t *testing.T) {
	c := newOnDemand(3)
	base, rec, start := archiveCamera(t, testToken, c)
	get := func(p string) (*http.Response, []byte) {
		t.Helper()
		return fetch(t, as(archive.User, testToken), http.MethodGet, base+p)
	}
	var s archive.Segments
	if r, b := get("/archive/segments" + archiveSpan(start, start.Add(time.Hour))); r.StatusCode != http.StatusOK || json.Unmarshal(b, &s) != nil || len(s.Segments) != 2 ||
		!s.Segments[0].Start.Equal(start) || s.Segments[0].User != "alex" || !s.Segments[1].Start.Equal(start.Add(time.Minute)) {
		t.Errorf("segments: %s %s", r.Status, b)
	}
	if r, b := get("/archive/segments" + archiveSpan(start.Add(-time.Hour), start)); string(b) != `{"segments":[]}`+"\n" {
		t.Errorf("none: %s %s", r.Status, b)
	}

	// Across the two files.
	from := start.Add(55 * time.Second)
	r, b := get("/archive/video" + archiveSpan(from, from.Add(10*time.Second)) + "&user=alex")
	if r.StatusCode != http.StatusOK || r.Header.Get(archive.HeaderStart) != "2027-03-05T16:00:54.000Z" || r.Header.Get(archive.HeaderEnd) != "2027-03-05T16:01:06.000Z" ||
		r.Header.Get(archive.HeaderNext) != "" || int64(len(b)) != r.ContentLength || !bytes.Contains(b[:16], []byte("ftyp")) {
		t.Errorf("video: %s %v, %d bytes", r.Status, r.Header, len(b))
	}
	if r, b := get("/archive/video" + archiveSpan(start.Add(time.Hour), start.Add(2*time.Hour))); r.StatusCode != http.StatusNotFound || !bytes.Contains(b, []byte("no saved video")) {
		t.Errorf("no video: %s %s", r.Status, b)
	}
	if r, _ := get("/archive/video" + archiveSpan(start, start.Add(61*time.Minute))); r.StatusCode != http.StatusBadRequest {
		t.Errorf("too long: %s", r.Status)
	}

	var f archive.Frames
	if r, b := get("/archive/frames" + archiveSpan(start, start.Add(time.Hour)) + "&limit=1"); r.StatusCode != http.StatusOK || json.Unmarshal(b, &f) != nil || len(f.Frames) != 1 ||
		!f.Frames[0].Time.Equal(start.Add(5*time.Second)) || f.Next == nil || !f.Next.Equal(start.Add(20500*time.Millisecond)) {
		t.Errorf("frames: %s %s", r.Status, b)
	}
	at := "?at=" + archive.FormatTime(start.Add(10*time.Second))
	if r, b := get("/archive/frame" + at); r.StatusCode != http.StatusOK || r.Header.Get(archive.HeaderTime) != "2027-03-05T16:00:05.000Z" || !bytes.HasPrefix(b, []byte{0xFF, 0xD8}) {
		t.Errorf("frame: %s %v", r.Status, r.Header)
	}
	if r, b := get("/archive/frame" + at + "&within=4s"); r.StatusCode != http.StatusNotFound {
		t.Errorf("no frame: %s %s", r.Status, b)
	}

	// Classification: off, then with models.
	if r, b := get("/archive/classification" + at); r.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("off: %s %s", r.Status, b)
	}
	gaming := activity.Result{Activity: activity.Gaming, Source: activity.Local, Inference: 1}
	c.models.Store(&models{remote: oneAnswer{err: errors.New("no answer")}, local: oneAnswer{r: gaming, asked: func(p activity.Frame) {
		if p.Rect != image.Rect(0, 0, 320, 180) {
			t.Errorf("asked about %v", p.Rect)
		}
	}}})
	if r, b := get("/archive/classification" + at); string(b) != `{"user":"alex","time":"2027-03-05T16:00:05Z","activities":["gaming"],"source":"local"}`+"\n" {
		t.Errorf("classification: %s %s", r.Status, b)
	}
	c.models.Store(&models{remote: oneAnswer{r: activity.Result{Activity: activity.SoftwareDevelopment, Second: activity.Gaming, Source: activity.Remote, Inference: 1}}})
	if r, b := get("/archive/classification" + at); string(b) != `{"user":"alex","time":"2027-03-05T16:00:05Z","activities":["software_development","gaming"],"source":"remote"}`+"\n" {
		t.Errorf("split screen: %s %s", r.Status, b)
	}
	c.models.Store(&models{remote: oneAnswer{err: errors.New("no answer")}})
	if r, b := get("/archive/classification" + at); r.StatusCode != http.StatusBadGateway {
		t.Errorf("no answer: %s %s", r.Status, b)
	}
	if r, b := get("/archive/classification" + at); r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Errorf("limit: %s %s", r.Status, b)
	}
	if n, ok := rec.Value("snoopy.camera.activity.classifications"); ok {
		t.Errorf("%v counted as what is on the screen", n)
	}

	// Who asked for what is in the log, but not what the answer was.
	lines := rec.Logs("archive: video for 2027-03-05T16:00:55.000Z to 2027-03-05T16:01:05.000Z over http: ok")
	if len(lines) != 1 {
		t.Errorf("log: %+v", rec.Logs("archive:"))
	}
	for _, secret := range []string{"gaming", "software_development", testToken, "alex", "127.0.0.1"} {
		for _, l := range rec.Logs("archive:") {
			if strings.Contains(l.Body, secret) {
				t.Errorf("%q is in the log that leaves the computer: %s", secret, l.Body)
			}
		}
	}
	op := func(s, result string) []attribute.KeyValue {
		return []attribute.KeyValue{attribute.String("operation", s), attribute.String("via", "http"), attribute.String("result", result)}
	}
	rec.Want(1, "snoopy.camera.archive.requests", op("video", "ok")...)
	rec.Want(1, "snoopy.camera.archive.requests", op("video", "not_found")...)
	rec.Want(2, "snoopy.camera.archive.requests", op("classify", "refused")...)
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func TestArchiveOverMCP(t *testing.T) {
	base, rec, start := archiveCamera(t, testToken, newOnDemand(10))
	connect := func(rt http.RoundTripper) (*mcp.ClientSession, error) {
		return mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(),
			&mcp.StreamableClientTransport{Endpoint: base + "/mcp", HTTPClient: &http.Client{Transport: rt}, MaxRetries: -1}, nil)
	}
	for what, rt := range map[string]http.RoundTripper{
		"nothing": http.DefaultTransport, "a wrong token": bearer(testToken + "x"), "the camera's password": bearer("hunter2"),
		"the camera's login": as("viewer", "hunter2"),
		"Digest":             as(archive.User, testToken), // does not protect the question
	} {
		if c, err := connect(rt); err == nil {
			_ = c.Close()
			t.Errorf("connected with %s", what)
		}
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions} {
			r, body := fetch(t, rt, method, base+"/mcp")
			if h := r.Header.Values("WWW-Authenticate"); r.StatusCode != http.StatusUnauthorized || len(h) != 1 || !strings.HasPrefix(h[0], "Bearer ") {
				t.Errorf("%s with %s: %s %q %s", method, what, r.Status, h, body)
			}
		}
	}
	c, err := connect(bearer(testToken))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	args := map[string]any{"from": archive.FormatTime(start.Add(55 * time.Second)), "to": archive.FormatTime(start.Add(65 * time.Second))}
	r, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_video", Arguments: args})
	if err != nil || r.IsError {
		t.Fatalf("%+v, %v", r, err)
	}
	var v archive.VideoLink
	if err := json.Unmarshal([]byte(r.Content[0].(*mcp.TextContent).Text), &v); err != nil || !strings.HasPrefix(v.URL, base+"/archive/download?") {
		t.Fatalf("%+v, %v", v, err)
	}
	// The address works without signing in, and only as it is.
	got, b := fetch(t, http.DefaultTransport, http.MethodGet, v.URL)
	if got.StatusCode != http.StatusOK || int64(len(b)) != v.Bytes || got.Header.Get(archive.HeaderStart) != archive.FormatTime(v.Start) || got.Header.Get(archive.HeaderEnd) != archive.FormatTime(v.End) {
		t.Errorf("%s %v, %d bytes; want %+v", got.Status, got.Header, len(b), v)
	}
	if got, _ := fetch(t, http.DefaultTransport, http.MethodGet, strings.Replace(v.URL, "user=alex", "user=", 1)); got.StatusCode != http.StatusForbidden {
		t.Errorf("for everybody: %s", got.Status)
	}
	rec.Want(1, "snoopy.camera.archive.requests", attribute.String("operation", "clip_info"), attribute.String("via", "mcp"), attribute.String("result", "ok"))
	rec.Want(1, "snoopy.camera.archive.requests", attribute.String("operation", "video"), attribute.String("via", "link"), attribute.String("result", "ok"))
	for _, sp := range rec.AllSpans() {
		for _, a := range sp.Attributes() {
			if s := a.Value.String(); strings.Contains(s, "signature") || strings.Contains(s, testToken) {
				t.Errorf("span %s: %s=%s", sp.Name(), a.Key, s)
			}
		}
	}
	if l := append(rec.Logs("signature"), rec.Logs(testToken)...); len(l) != 0 {
		t.Errorf("logged: %+v", l)
	}
}

// TestTwoVideosAtATime: a client that does not read its video keeps others
// out, but not for ever, and the camera does not suffer.
func TestTwoVideosAtATime(t *testing.T) {
	cfg := testConfig(t)
	cfg.VideoDir = t.TempDir()
	a := newSavedArchive(cfg, newOnDemand(0))
	a.cuts <- struct{}{}
	q := archive.Query{From: time.Unix(1e9, 0), To: time.Unix(1e9+1, 0)}
	if _, err := a.Video(t.Context(), q); !errors.Is(err, archive.ErrNoVideo) {
		t.Errorf("the second: %v", err)
	}
	a.cuts <- struct{}{}
	if _, err := a.Video(t.Context(), q); archive.Result(err) != "refused" {
		t.Errorf("the third: %v", err)
	}
	<-a.cuts
	if _, err := a.Video(t.Context(), q); !errors.Is(err, archive.ErrNoVideo) { // gave its place back
		t.Errorf("after one ended: %v", err)
	}
}

func TestClassifyLimit(t *testing.T) {
	o := newOnDemand(2)
	now := time.Unix(1e9, 0)
	o.now = func() time.Time { return now }
	for i, want := range []string{"ok", "ok", "refused"} {
		if err := o.allow(); archive.Result(err) != want {
			t.Errorf("%d: %v", i, err)
		}
	}
	now = now.Add(time.Minute)
	if err := o.allow(); err != nil {
		t.Errorf("a minute later: %v", err)
	}
	if err := newOnDemand(0).allow(); archive.Result(err) != "refused" {
		t.Errorf("turned off: %v", err)
	}
}

// TestSharedModel: the sampler and the archive take turns, and nobody uses the
// model once it is closed.
func TestSharedModel(t *testing.T) {
	var busy sync.Mutex
	s := &shared{c: oneAnswer{asked: func(activity.Frame) {
		if !busy.TryLock() {
			t.Error("used twice at a time")
			return
		}
		time.Sleep(time.Millisecond)
		busy.Unlock()
	}}}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { _, _ = s.Classify(t.Context(), activity.Frame{}) })
		wg.Go(func() { _, _ = once{s}.Classify(t.Context(), activity.Frame{}) })
	}
	wg.Wait()
	_ = s.Close()
	if _, err := (once{s}).Classify(t.Context(), activity.Frame{}); err == nil {
		t.Error("used after it was closed")
	}
}

func TestArchiveRoutesAreNamed(t *testing.T) {
	for _, p := range append([]string{archive.DownloadPath, archive.MCPPath}, archive.Routes...) {
		if route(p) != p {
			t.Errorf("%s has no route", p)
		}
	}
	if r := route("/archive/" + url.PathEscape("alex")); r != "" {
		t.Errorf("a path of the client's is a route: %s", r)
	}
}
