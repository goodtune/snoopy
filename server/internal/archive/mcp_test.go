package archive_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"snoopy/internal/archive"
	"snoopy/internal/archive/archivetest"
)

// connect serves a over MCP and returns a client.
func connect(t *testing.T, a archive.Archive) (*mcp.ClientSession, *httptest.Server, *[]error) {
	t.Helper()
	failed := &[]error{}
	m := &archive.MCP{Version: "1.2", Archive: a, MaxClip: time.Hour, Links: archive.NewLinks(), Failed: func(_ context.Context, err error) { *failed = append(*failed, err) }}
	s := httptest.NewServer(m.Handler(func(*http.Request) string { return "http" }))
	t.Cleanup(s.Close)
	c, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: s.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, s, failed
}

func TestTools(t *testing.T) {
	c, _, _ := connect(t, &archivetest.Archive{})
	if i := c.InitializeResult(); i.ServerInfo.Name != "snoopy-camera" || i.ServerInfo.Version != "1.2" || !strings.Contains(i.Instructions, "RFC 3339") || i.Capabilities.Logging != nil { //nolint:staticcheck // not offered
		t.Errorf("%+v", i)
	}
	l, err := c.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range l.Tools {
		names = append(names, tool.Name)
		a := tool.Annotations
		if !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint != (tool.Name == "classify_frame") {
			t.Errorf("%s: %+v", tool.Name, a)
		}
		var in struct {
			Properties map[string]struct{ Description string }
			Required   []string
		}
		b, _ := json.Marshal(tool.InputSchema)
		if err := json.Unmarshal(b, &in); err != nil || len(in.Properties) < 3 || len(in.Required) == 0 || tool.OutputSchema == nil {
			t.Errorf("%s: %s, %v", tool.Name, b, err)
		}
		for n, p := range in.Properties {
			if p.Description == "" {
				t.Errorf("%s: %s has no description", tool.Name, n)
			}
		}
	}
	if got := strings.Join(names, " "); got != "classify_frame get_frame get_video list_frames list_segments" {
		t.Errorf("tools: %s", got)
	}
}

func call(t *testing.T, c *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	r, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return r
}

func textOf(r *mcp.CallToolResult) string {
	if len(r.Content) == 0 {
		return ""
	}
	c, _ := r.Content[0].(*mcp.TextContent)
	if c == nil {
		return ""
	}
	return c.Text
}

var (
	anHour = map[string]any{"from": "2027-03-05T16:00:00Z", "to": "2027-03-05T17:00:00Z", "user": "alex"}
	aTime  = map[string]any{"at": "2027-03-05T17:03:00+01:00"}
)

func with(m map[string]any, k string, v any) map[string]any {
	out := map[string]any{k: v}
	for a, b := range m {
		if a != k {
			out[a] = b
		}
	}
	return out
}

func TestCallTools(t *testing.T) {
	a := &archivetest.Archive{}
	c, s, _ := connect(t, a)
	for _, x := range []struct {
		tool string
		args map[string]any
		want string
		more int
	}{
		{"list_segments", anHour, `{"segments":[{"id":"2027-03-05_16-02-11_alex","user":"alex","start":"2027-03-05T16:02:11.25Z","end":"2027-03-05T16:03:11.25Z","bytes":5}]}`, 0},
		{"list_frames", with(anHour, "limit", 9), `{"frames":[{"id":"20270305T160211.250Z_alex","user":"alex","time":"2027-03-05T16:02:11.25Z","bytes":22}],"next":"2027-03-05T16:02:20.25Z"}`, 0},
		{"get_frame", aTime, `{"id":"20270305T160211.250Z_alex","user":"alex","time":"2027-03-05T16:02:11.25Z","bytes":22}`, 1},
		{"classify_frame", aTime, `{"user":"alex","time":"2027-03-05T16:02:11.25Z","activities":["software_development","gaming"],"source":"remote"}`, 0},
	} {
		r := call(t, c, x.tool, x.args)
		if r.IsError || textOf(r) != x.want || len(r.Content) != 1+x.more {
			t.Errorf("%s: %s, %d contents", x.tool, textOf(r), len(r.Content))
		}
		if b, _ := json.Marshal(r.StructuredContent); len(b) < 20 {
			t.Errorf("%s: structured %s", x.tool, b)
		}
		if x.tool == "get_frame" {
			if i, ok := r.Content[1].(*mcp.ImageContent); !ok || string(i.Data) != archivetest.JPEG || i.MIMEType != "image/jpeg" {
				t.Errorf("picture: %+v", r.Content[1])
			}
		}
	}

	for _, embed := range []bool{false, true} {
		r := call(t, c, "get_video", with(anHour, "embed", embed))
		var v archive.VideoLink
		if err := json.Unmarshal([]byte(textOf(r)), &v); err != nil || r.IsError || v.Embedded != embed || v.Bytes != 18 || v.Next == nil ||
			!strings.HasPrefix(v.URL, s.URL+"/archive/download?") || time.Until(v.Expires) > archive.LinkTime || time.Until(v.Expires) < archive.LinkTime-time.Minute {
			t.Errorf("get_video: %s", textOf(r))
		}
		if !strings.Contains(textOf(r), v.URL) {
			t.Errorf("the address is not in the text as it is: %s", textOf(r))
		}
		if embed {
			if e, ok := r.Content[1].(*mcp.EmbeddedResource); !ok || string(e.Resource.Blob) != archivetest.Video || e.Resource.MIMEType != "video/mp4" {
				t.Errorf("video: %+v", r.Content[1])
			}
		}
	}
	if want := "segments alex,frames alex,frame,classify,clip_info alex,clip_info alex,video alex"; strings.Join(a.Asked, ",") != want {
		t.Errorf("asked %v", a.Asked)
	}
}

func TestToolErrors(t *testing.T) {
	a := &archivetest.Archive{}
	c, _, failed := connect(t, a)
	for _, x := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"list_segments", with(anHour, "from", "16:00"), "RFC 3339"},
		{"list_segments", with(anHour, "camera", "x"), "camera"}, // not known here
		{"get_video", with(anHour, "to", "2027-03-05T17:00:01Z"), "at most 1h"},
		{"list_frames", with(anHour, "limit", 5000), "limit"},
		{"get_frame", map[string]any{}, "at"},
	} {
		if r := call(t, c, x.tool, x.args); !r.IsError || !strings.Contains(textOf(r), x.want) {
			t.Errorf("%s %v: %s", x.tool, x.args, textOf(r))
		}
	}
	if len(a.Asked) != 0 {
		t.Errorf("the archive was asked: %v", a.Asked)
	}
	a.Err = archive.ErrNoFrame
	if r := call(t, c, "get_frame", aTime); !r.IsError || !strings.Contains(textOf(r), "no saved frame") || len(r.Content) != 1 {
		t.Errorf("%+v", r.Content)
	}
	a.Err = errors.New("open /var/lib/secret: broken")
	if r := call(t, c, "get_frame", aTime); !r.IsError || strings.Contains(textOf(r), "secret") || len(*failed) != 1 {
		t.Errorf("%s, failed %v", textOf(r), *failed)
	}
}

func TestMCPLimits(t *testing.T) {
	_, s, _ := connect(t, &archivetest.Archive{})
	do := func(method, body string, header ...string) *http.Response {
		req, _ := http.NewRequestWithContext(t.Context(), method, s.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r
	}
	const ping = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	if r := do("POST", ping); r.StatusCode != http.StatusOK || r.Header.Get("Mcp-Session-Id") != "" {
		t.Errorf("%s %v", r.Status, r.Header)
	}
	if r := do("POST", strings.Repeat(" ", 300<<10)+ping); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a long request: %s", r.Status)
	}
	if r := do("POST", ping, "Origin", "https://elsewhere.example"); r.StatusCode != http.StatusForbidden {
		t.Errorf("from another site: %s", r.Status)
	}
	if r := do("GET", ""); r.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %s", r.Status)
	}
}

func TestLinks(t *testing.T) {
	a := &archivetest.Archive{}
	l := archive.NewLinks()
	h := &archive.Handler{Archive: a, MaxClip: time.Hour}
	get := func(address string) (int, string) {
		w := httptest.NewRecorder()
		func() {
			defer func() { _ = recover() }()
			l.Download(w, httptest.NewRequest(http.MethodGet, address, nil), func(_ context.Context, camera string) (*archive.Handler, error) {
				if camera != "" && camera != "desk" {
					return nil, archive.Errorf(http.StatusNotFound, "no such camera")
				}
				return h, nil
			})
		}()
		b, _ := io.ReadAll(bytes.NewReader(w.Body.Bytes()))
		return w.Code, string(b)
	}
	c, _ := a.Clip(t.Context(), archive.Query{})
	good, _ := l.Make("desk", c)
	if code, body := get(good); code != http.StatusOK || body != archivetest.Video {
		t.Fatalf("%d %s", code, body)
	}
	a.Asked = nil
	u, err := url.Parse(good)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"from": "2027-03-05T15:00:00.000Z", "to": "2027-03-05T18:00:00.000Z", "user": "sam", "camera": "other", "expires": "99999999999", "signature": "", "more": "x",
	} {
		q := u.Query()
		q.Set(k, v)
		if code, body := get(u.Path + "?" + q.Encode()); code != http.StatusForbidden {
			t.Errorf("with another %s: %d %s", k, code, body)
		}
	}
	for k := range u.Query() {
		q := u.Query()
		q.Del(k)
		if code, _ := get(u.Path + "?" + q.Encode()); code != http.StatusForbidden {
			t.Errorf("without %s: %d", k, code)
		}
		if k == "signature" { // only the first one counts
			continue
		}
		q = u.Query()
		q.Add(k, "x")
		if code, _ := get(u.Path + "?" + q.Encode()); code != http.StatusForbidden {
			t.Errorf("with two of %s: %d", k, code)
		}
	}
	other, _ := archive.NewLinks().Make("desk", c)
	if code, _ := get(other); code != http.StatusForbidden {
		t.Errorf("from before a restart: %d", code)
	}
	if code, _ := get(archive.DownloadPath); code != http.StatusForbidden {
		t.Errorf("without anything: %d", code)
	}
	if len(a.Asked) != 0 {
		t.Errorf("asked %v", a.Asked)
	}
}
