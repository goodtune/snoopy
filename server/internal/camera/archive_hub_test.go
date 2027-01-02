package camera

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/archive"
	"snoopy/internal/camera/activity/remote/remotetest"
	"snoopy/internal/hub"
	"snoopy/internal/hub/registry"
	"snoopy/internal/telemetry/telemetrytest"
)

// TestArchivesAtTheHub asks a real camera for its past through a real hub.
func TestArchivesAtTheHub(t *testing.T) {
	model := remotetest.New(t, remotetest.Activity("gaming", "coding"))
	r := testConfig(t).ActivityRemote
	r.URL, r.Key = model.URL, remotetest.Key
	in, _ := watched(t)
	c := newOnDemand(1)
	c.models.Store(&models{remote: newRemote(r, nil, in)})
	base, camera, start := archiveCamera(t, testToken, c)
	static, err := registry.ParseStatic("desk=" + strings.TrimPrefix(base, "http://") + ",away=127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	const hubToken = "another-token-for-the-hub-itself"
	rec := telemetrytest.New(t, "hub")
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan net.Addr, 1), make(chan error, 1)
	go func() {
		done <- hub.Run(ctx, hub.Config{
			Addr: "127.0.0.1", PlainHTTP: true, ProbeInterval: 50 * time.Millisecond, Static: static, User: "watcher", Password: "pw",
			CameraLogins: []hub.CameraLogin{{Desktop: "*", User: "viewer", Password: "hunter2"}},
			MCPToken:     hubToken, ArchiveTokens: []hub.ArchiveToken{{Desktop: "*", Token: testToken}},
		}, hub.Options{Telemetry: rec.Telemetry, Browser: noBrowser{}, Ready: func(a, _ net.Addr) { ready <- a }})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	address := "http://" + (<-ready).String()
	until(t, "the desktop", func() bool { n, _ := rec.Value("snoopy.hub.services", attribute.Bool("online", true)); return n == 1 })
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: address + "/mcp", HTTPClient: &http.Client{Transport: bearer(hubToken)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	ask := func(tool string, args map[string]any) (*mcp.CallToolResult, string) {
		t.Helper()
		r, err := client.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return r, r.Content[0].(*mcp.TextContent).Text
	}
	at := func(d time.Duration) string { return archive.FormatTime(start.Add(d)) }
	if _, s := ask("list_segments", map[string]any{"from": at(0), "to": at(time.Hour)}); strings.Count(s, `"id":`) != 2 || !strings.Contains(s, `"camera_name":"away","status":"offline"`) {
		t.Errorf("segments: %s", s)
	}
	got, s := ask("get_frame", map[string]any{"camera": "desk", "at": at(10 * time.Second)})
	if got.IsError || len(got.Content) != 2 || !strings.Contains(s, `"time":"2027-03-05T16:00:05Z"`) {
		t.Errorf("frame: %s", s)
	}
	// Two activities share the screen: both, in the model's order.
	if r, s := ask("classify_frame", map[string]any{"camera": "desk", "at": at(10 * time.Second)}); r.IsError || !strings.Contains(s, `"activities":["gaming","software_development"],"source":"remote"`) {
		t.Errorf("classification: %s", s)
	}
	if r, s := ask("classify_frame", map[string]any{"camera": "desk", "at": at(10 * time.Second)}); !r.IsError || !strings.HasPrefix(s, "desk: ") {
		t.Errorf("classification over the limit: %s", s)
	}
	// The whole span that a camera allows, which the video is longer than.
	_, s = ask("get_video", map[string]any{"camera": "desk", "from": at(55 * time.Second), "to": at(65 * time.Second)})
	var v archive.VideoLink
	if err := json.Unmarshal([]byte(s), &v); err != nil || !strings.HasPrefix(v.URL, address+"/archive/download?") {
		t.Fatalf("video: %s, %v", s, err)
	}
	file, b := fetch(t, http.DefaultTransport, http.MethodGet, v.URL)
	if file.StatusCode != http.StatusOK || int64(len(b)) != v.Bytes || file.Header.Get(archive.HeaderStart) != archive.FormatTime(v.Start) || string(b[4:8]) != "ftyp" {
		t.Errorf("download: %s %v, %d bytes; want %+v", file.Status, file.Header, len(b), v)
	}
	if got, _ := fetch(t, http.DefaultTransport, http.MethodGet, strings.Replace(v.URL, "expires=", "expires=9", 1)); got.StatusCode != http.StatusForbidden {
		t.Errorf("with another expiry: %s", got.Status)
	}

	rec.Want(1, "snoopy.hub.archive.requests", attribute.String("operation", "video"), attribute.String("via", "link"), attribute.String("result", "ok"))
	if l := rec.Logs(`archive: video of "desk"`); len(l) != 1 || l[0].Attrs["desktop"] != "desk" {
		t.Errorf("log: %+v", rec.Logs("archive:"))
	}
	until(t, "the trace", func() bool {
		for _, far := range camera.Spans("GET /archive/frame") {
			for _, near := range rec.Spans("POST /mcp") {
				if far.SpanContext().TraceID() == near.SpanContext().TraceID() {
					return true
				}
			}
		}
		return false
	})
	for _, r := range []*telemetrytest.Recorder{rec, camera} {
		for _, secret := range []string{hubToken, testToken, "signature", "127.0.0.1", "alex", "gaming", "software_development"} {
			for _, l := range r.Logs(secret) {
				t.Errorf("%q in the log: %s", secret, l.Body)
			}
			for _, sp := range r.AllSpans() {
				for _, a := range sp.Attributes() {
					if strings.Contains(a.Value.String(), secret) {
						t.Errorf("%q in span %s: %s", secret, sp.Name(), a.Key)
					}
				}
			}
		}
	}
}
