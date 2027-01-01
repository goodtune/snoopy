package camera

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/hub"
	"snoopy/internal/hub/discovery"
	"snoopy/internal/hub/registry"
	"snoopy/internal/telemetry/telemetrytest"
)

type noBrowser struct{}

func (noBrowser) Browse(ctx context.Context, _ func(discovery.Event)) error { <-ctx.Done(); return nil }

// One trace covers a request to snoopy-hub and the one it makes to
// snoopy-camera for it. What the hub does all the time starts no traces.
func TestTraceFromHubToCamera(t *testing.T) {
	in, camera := watched(t)
	addr := serveCamera(t, in)
	static, err := registry.ParseStatic("desk=" + addr)
	if err != nil {
		t.Fatal(err)
	}
	rec := telemetrytest.New(t, "hub")
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan net.Addr, 1), make(chan error, 1)
	go func() {
		done <- hub.Run(ctx, hub.Config{
			Addr: "127.0.0.1", PlainHTTP: true, ProbeInterval: 50 * time.Millisecond, Static: static,
			CameraLogins: []hub.CameraLogin{{Desktop: "*", User: "viewer", Password: "hunter2"}},
		}, hub.Options{Telemetry: rec.Telemetry, Browser: noBrowser{}, Ready: func(a, _ net.Addr) { ready <- a }})
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	defer stop()
	var url string
	select {
	case a := <-ready:
		url = "http://" + a.String()
	case err := <-done:
		t.Fatal(err)
	}
	get := func(path string) *http.Response {
		t.Helper()
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	online := attribute.Bool("online", true)
	until(t, "the desktop", func() bool { n, _ := rec.Value("snoopy.hub.services", online); return n == 1 })
	until(t, "the stream", func() bool { return len(camera.Spans("GET /sse/image")) == 1 })
	var list []struct{ ID string }
	resp := get("/api/services")
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || len(list) != 1 {
		t.Fatalf("services = %v, %v", list, err)
	}
	_ = resp.Body.Close()
	resp = get("/s/" + list[0].ID + "/images/waiting.jpg")
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "jpeg" {
		t.Fatalf("picture = %q, %v", b, err)
	}
	_ = resp.Body.Close()

	const atHub, atCamera = "GET /s/{id}/images/{file}", "GET /images/{file}"
	until(t, "the spans", func() bool { return len(rec.Spans(atHub)) == 1 && len(camera.Spans(atCamera)) == 1 })
	server, client, far := rec.Spans(atHub)[0], rec.Spans("GET"), camera.Spans(atCamera)[0]
	if len(client) != 1 || client[0].Parent().SpanID() != server.SpanContext().SpanID() ||
		far.Parent().SpanID() != client[0].SpanContext().SpanID() || far.SpanContext().TraceID() != server.SpanContext().TraceID() {
		t.Errorf("not one trace:\n%v\n%v\n%v", server.SpanContext(), client, far.SpanContext())
	}
	if telemetrytest.Attr(server, "snoopy.hub.desktop") != "desk" || telemetrytest.Attr(far, "http.response.status_code") != "200" {
		t.Errorf("attributes: %v, %v", server.Attributes(), far.Attributes())
	}
	// Opening a stream is a trace of its own, over at once on both sides.
	connect, opened := rec.Spans("snoopy.hub.upstream.connect")[0], camera.Spans("GET /sse/image")[0]
	if opened.SpanContext().TraceID() != connect.SpanContext().TraceID() || !slices.Equal(telemetrytest.Events(opened), []string{"snoopy.stream.opened"}) {
		t.Errorf("stream: %v, %v, %v", connect.SpanContext(), opened.SpanContext(), telemetrytest.Events(opened))
	}

	rec.Want(0, "snoopy.hub.viewers")
	events := get("/api/events")
	rec.Want(1, "snoopy.hub.viewers")
	if s := rec.Spans("GET /api/events"); len(s) != 1 || !slices.Equal(telemetrytest.Events(s[0]), []string{"snoopy.stream.opened"}) {
		t.Errorf("spans of an open stream: %v", s)
	}
	_ = events.Body.Close()
	until(t, "the viewer to leave", func() bool { n, _ := rec.Value("snoopy.hub.viewers"); return n == 0 })

	// By now there were many probes and a few new pictures.
	time.Sleep(200 * time.Millisecond)
	if n := len(rec.AllSpans()); n != 5 {
		t.Errorf("%d spans at the hub, want 5", n)
	}
	if n := len(camera.AllSpans()); n != 2 {
		t.Errorf("%d spans at the camera, want 2", n)
	}
	for _, s := range slices.Concat(rec.AllSpans(), camera.AllSpans()) {
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.String(), "127.0.0.1") {
				t.Errorf("address in %s: %s=%s", s.Name(), a.Key, a.Value.String())
			}
		}
	}
	for _, r := range []*telemetrytest.Recorder{rec, camera} {
		for _, l := range r.Logs("") {
			for k, v := range l.Attrs {
				if strings.Contains(v, "127.0.0.1") {
					t.Errorf("address in %q: %s=%s", l.Body, k, v)
				}
			}
			if strings.Contains(l.Body, "127.0.0.1") || strings.Contains(l.Body, "hunter2") {
				t.Errorf("log: %q", l.Body)
			}
		}
	}
	for _, k := range slices.Concat(rec.AttributeKeys("http."), camera.AttributeKeys("http.")) {
		if strings.HasPrefix(k, "server.") || strings.HasPrefix(k, "client.") || strings.HasPrefix(k, "network.peer") {
			t.Errorf("HTTP metrics have %s", k)
		}
	}
	stop()
}
