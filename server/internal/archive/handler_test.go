package archive_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"snoopy/internal/archive"
	"snoopy/internal/archive/archivetest"
)

func serve(t *testing.T, a archive.Archive) (get func(method, path string, header ...string) (*http.Response, string), failed *[]error) {
	failed = &[]error{}
	s := httptest.NewServer(&archive.Handler{Archive: a, MaxClip: time.Hour, Failed: func(_ context.Context, err error) { *failed = append(*failed, err) }})
	t.Cleanup(s.Close)
	return func(method, path string, header ...string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, s.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		return r, string(b)
	}, failed
}

const span = "from=2027-03-05T16:00:00Z&to=2027-03-05T17:00:00Z"

func TestAnswers(t *testing.T) {
	get, _ := serve(t, &archivetest.Archive{})
	for path, want := range map[string]string{
		"/archive/segments?" + span:                       `{"segments":[{"id":"2027-03-05_16-02-11_alex","user":"alex","start":"2027-03-05T16:02:11.25Z","end":"2027-03-05T16:03:11.25Z","bytes":5}]}`,
		"/archive/frames?limit=9&" + span:                 `{"frames":[{"id":"20270305T160211.250Z_alex","user":"alex","time":"2027-03-05T16:02:11.25Z","bytes":22}],"next":"2027-03-05T16:02:20.25Z"}`,
		"/archive/frame?at=2027-03-05T17:03:00%2B01:00":   archivetest.JPEG,
		"/archive/frame?at=2027-03-05T17:03:00+01:00":     archivetest.JPEG, // not escaped
		"/archive/classification?at=2027-03-05T16:03:00Z": `{"user":"alex","time":"2027-03-05T16:02:11.25Z","activities":["software_development","gaming"],"source":"remote"}`,
		"/archive/video?" + span:                          archivetest.Video,
	} {
		r, body := get("GET", path)
		if r.StatusCode != http.StatusOK || strings.TrimSpace(body) != want || r.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %s %v %s", path, r.Status, r.Header, body)
		}
	}
	for _, method := range []string{"GET", "HEAD"} {
		r, _ := get(method, "/archive/video?"+span)
		for k, v := range map[string]string{
			"X-Snoopy-Start": "2027-03-05T16:02:11.250Z", "X-Snoopy-End": "2027-03-05T16:03:11.250Z", "X-Snoopy-Next": "2027-03-05T17:02:11.250Z",
			"X-Snoopy-User": "alex", "Content-Type": "video/mp4", "Content-Length": "18",
		} {
			if r.Header.Get(k) != v {
				t.Errorf("%s: %s is %q, want %q", method, k, r.Header.Get(k), v)
			}
		}
	}
	if r, _ := get("GET", "/archive/frame?at=2027-03-05T16:03:00Z"); r.Header.Get("X-Snoopy-Time") != "2027-03-05T16:02:11.250Z" || r.Header.Get("Content-Type") != "image/jpeg" {
		t.Errorf("frame: %v", r.Header)
	}
}

func TestBadQuestions(t *testing.T) {
	a := &archivetest.Archive{}
	get, _ := serve(t, a)
	for path, want := range map[string]string{
		"/archive/segments":                                                         "from is missing",
		"/archive/segments?from=2027-03-05T16:00:00Z":                               "to is missing",
		"/archive/segments?from=2027-03-05T16:00:00&to=2027-03-05T17:00:00Z":        "time zone",
		"/archive/segments?from=yesterday&to=now":                                   "RFC 3339",
		"/archive/segments?from=0001-01-01T00:00:00Z&to=2027-03-05T17:00:00Z":       "RFC 3339",
		"/archive/segments?from=2027-03-05T17:00:00Z&to=2027-03-05T17:00:00Z":       "before",
		"/archive/segments?from=2027-01-01T00:00:00Z&to=2027-03-05T17:00:00Z":       "at most 31 days",
		"/archive/video?from=2027-03-05T16:00:00Z&to=2027-03-05T17:00:11Z":          "at most 1h",
		"/archive/video?usr=alex&" + span:                                           "unknown parameter",
		"/archive/video?user=alex&user=sam&" + span:                                 "more than once",
		"/archive/video?user=" + strings.Repeat("x", 300) + "&" + span:              "too long",
		"/archive/frames?limit=0&" + span:                                           "limit",
		"/archive/frames?limit=1001&" + span:                                        "limit",
		"/archive/frames?limit=x&" + span:                                           "limit",
		"/archive/frame?at=2027-03-05T16:00:00Z&within=-1s":                         "within",
		"/archive/frame?at=2027-03-05T16:00:00Z&within=25h":                         "within",
		"/archive/frame?at=x":                                                       "RFC 3339",
		"/archive/segments?from=2027-03-05T16:00:00Z&to=2027-03-05T17:00:00Z&x=%zz": "cannot be read",
	} {
		r, body := get("GET", path)
		var e struct{ Error string }
		if r.StatusCode != http.StatusBadRequest || json.Unmarshal([]byte(body), &e) != nil || !strings.Contains(e.Error, want) {
			t.Errorf("%s: %s %s, want %q", path, r.Status, body, want)
		}
	}
	for _, c := range []struct {
		method, path string
		header       []string
		want         int
	}{
		{"POST", "/archive/video?" + span, nil, http.StatusMethodNotAllowed},
		{"DELETE", "/archive/video?" + span, nil, http.StatusMethodNotAllowed},
		{"HEAD", "/archive/classification?at=2027-03-05T16:03:00Z", nil, http.StatusMethodNotAllowed},
		{"GET", "/archive/", nil, http.StatusNotFound},
		{"GET", "/archive/video/../../etc/passwd", nil, http.StatusNotFound},
		{"GET", "/archive/2027-03-05_16-02-11_alex.mp4", nil, http.StatusNotFound},
		{"GET", "/archive/video?" + span, []string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
	} {
		if r, body := get(c.method, c.path, c.header...); r.StatusCode != c.want {
			t.Errorf("%s %s: %s %s", c.method, c.path, r.Status, body)
		}
	}
	if len(a.Asked) != 0 {
		t.Errorf("the archive was asked: %v", a.Asked)
	}
}

func TestErrors(t *testing.T) {
	a := &archivetest.Archive{Err: archive.ErrNoVideo}
	get, failed := serve(t, a)
	if r, body := get("GET", "/archive/video?"+span); r.StatusCode != http.StatusNotFound || !strings.Contains(body, "no saved video") {
		t.Errorf("%s %s", r.Status, body)
	}
	a.Err = &archive.Error{Status: 429, Text: "slow down", RetryAfter: 1500 * time.Millisecond}
	if r, _ := get("GET", "/archive/video?"+span); r.StatusCode != 429 || r.Header.Get("Retry-After") != "2" {
		t.Errorf("%s %v", r.Status, r.Header)
	}
	if len(*failed) != 0 {
		t.Errorf("failed: %v", *failed)
	}
	a.Err = errors.New("open /var/lib/secret: broken")
	if r, body := get("GET", "/archive/segments?"+span); r.StatusCode != http.StatusInternalServerError || strings.Contains(body, "secret") || len(*failed) != 1 {
		t.Errorf("%s %s, failed %v", r.Status, body, *failed)
	}
}

type broken struct{ archivetest.Archive }

type half struct{}

func (half) WriteTo(w io.Writer) (int64, error) {
	n, _ := w.Write([]byte("half"))
	return int64(n), errors.New("the disk is gone")
}

func (b *broken) Video(ctx context.Context, q archive.Query) (*archive.Video, error) {
	v, err := b.Archive.Video(ctx, q)
	v.WriterTo = half{}
	return v, err
}

// TestHalfAVideo: the client has to notice.
func TestHalfAVideo(t *testing.T) {
	var failed error
	s := httptest.NewServer(&archive.Handler{Archive: &broken{}, MaxClip: time.Hour, Failed: func(_ context.Context, err error) { failed = err }})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/archive/video?"+span, nil)
	r, err := http.DefaultClient.Do(req)
	if err == nil {
		_, err = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}
	s.Close() // waits for the handler
	if err == nil || failed == nil {
		t.Errorf("client: %v, log: %v", err, failed)
	}
}

func TestTokens(t *testing.T) {
	for s, ok := range map[string]bool{
		"": false, "short": false, strings.Repeat("a", 23): false, strings.Repeat("a", 24): true, strings.Repeat("a", 24) + "==": true,
		strings.Repeat("a", 24) + " b": false, strings.Repeat("a", 24) + `"`: false, strings.Repeat("a", 600): false,
	} {
		if err := archive.CheckToken(s); (err == nil) != ok || err != nil && len(s) > 5 && strings.Contains(err.Error(), s) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{time.Hour: "1h", 90 * time.Minute: "90m", 24 * time.Hour: "24h", archive.MaxList: "31 days", 90 * time.Second: "1m30s"} {
		if got := archive.Duration(d); got != want {
			t.Errorf("%v: %s", d, got)
		}
	}
}
