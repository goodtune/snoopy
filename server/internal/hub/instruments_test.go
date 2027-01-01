package hub

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/hub/hubtest"
	"snoopy/internal/telemetry/telemetrytest"
)

func TestTelemetryOfDesktopThatGoesAway(t *testing.T) {
	fake := hubtest.NewFake()
	host, port := fake.HostPort()
	rec := telemetrytest.New(t, "hub")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	c := Config{Addr: "127.0.0.1", PlainHTTP: true, ProbeInterval: 20 * time.Millisecond, Static: mustStatic(t, "desk="+host+":"+strconv.Itoa(port))}
	go func() { done <- Run(ctx, c, Options{Telemetry: rec.Telemetry, Browser: idleBrowser{}}) }()
	services := func(online bool) float64 {
		n, _ := rec.Value("snoopy.hub.services", attribute.Bool("online", online))
		return n
	}
	waitFor(t, func() bool { return services(true) == 1 && services(false) == 0 && fake.OpenStreams() == 1 })
	if _, ok := rec.Value("snoopy.hub.probe.failures"); ok {
		t.Error("a failed probe of a desktop that answers")
	}
	fake.DropStreams()
	waitFor(t, func() bool { n, _ := rec.Value("snoopy.hub.upstream.reconnects"); return n >= 1 })
	fake.Close()
	waitFor(t, func() bool { n, _ := rec.Value("snoopy.hub.probe.failures"); return n >= 1 && services(false) == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// "no -user": the severity is in its own field, not in the text.
	l := rec.Logs("anyone who can reach the hub")
	if len(l) != 1 || l[0].Severity != "WARN" || strings.HasPrefix(l[0].Body, "Warning") || l[0].Attrs["component"] != "hub" {
		t.Errorf("logs = %+v", l)
	}
	if l := rec.Logs(`Service "desk"`); len(l) == 0 || l[0].Attrs["desktop"] != "desk" {
		t.Errorf("logs = %+v", l)
	}
}

func TestTelemetryOfHTTPRequests(t *testing.T) {
	rec := telemetrytest.New(t, "hub")
	ready := make(chan string, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	c := Config{Addr: "127.0.0.1", PlainHTTP: true, ProbeInterval: time.Second, User: "viewer", Password: "pw"}
	go func() {
		done <- Run(ctx, c, Options{Telemetry: rec.Telemetry, Browser: idleBrowser{}, Ready: func(a, _ net.Addr) { ready <- a.String() }})
	}()
	base := "http://" + <-ready
	for _, r := range []struct{ path, password string }{{"/wall?s=secret-query", "pw"}, {"/wall", "nope"}, {"/healthz", "pw"}, {"/nowhere/at/all", "pw"}} {
		req, _ := http.NewRequest(http.MethodGet, base+r.path, nil)
		req.SetBasicAuth("viewer", r.password)
		req.Header.Set("User-Agent", "secret-browser")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	waitFor(t, func() bool { return len(rec.AllSpans()) == 3 })
	rec.Want(3, "http.server.request.duration")
	rec.Want(1, "http.server.request.duration", attribute.Int("http.response.status_code", 401))
	if s := rec.Spans("GET /wall"); len(s) != 1 || telemetrytest.Attr(s[0], "http.route") != "/wall" {
		t.Errorf("spans = %v", s)
	}
	for _, s := range rec.AllSpans() {
		for _, a := range s.Attributes() {
			for _, secret := range []string{"secret", "127.0.0.1", "nowhere"} {
				if strings.Contains(a.Value.String(), secret) {
					t.Errorf("%s: %s=%s", s.Name(), a.Key, a.Value.String())
				}
			}
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
