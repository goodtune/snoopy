package camera

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/attest/logind"
	"snoopy/internal/camera/frames"
	"snoopy/internal/camera/onvif"
	"snoopy/internal/digest"
	"snoopy/internal/telemetry"
	"snoopy/internal/telemetry/telemetrytest"
)

// testInstruments only log, to the test.
func testInstruments(t *testing.T) *instruments {
	return newInstruments(telemetry.Nop(telemetry.Logf(t.Logf)))
}

func watched(t *testing.T) (*instruments, *telemetrytest.Recorder) {
	rec := telemetrytest.New(t, "camera")
	in := newInstruments(rec.Telemetry)
	in.sources, in.readers = func() int { return 0 }, func() int { return 0 }
	return in, rec
}

func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

func TestTelemetryOfSources(t *testing.T) {
	in, rec := watched(t)
	src := newSource(in)
	in.observe()
	path := filepath.Join(t.TempDir(), "s")
	l, err := listenFrames(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = src.serve(ctx, l) }()
	defer func() { cancel(); <-done }()
	rec.Want(0, "snoopy.camera.sources")
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := frames.Write(c, []byte("jpeg")); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "three frames", func() bool { n, _ := rec.Value("snoopy.camera.frames.received"); return n == 3 })
	rec.Want(1, "snoopy.camera.sources")
	_ = c.Close()
	until(t, "the end", func() bool { n, _ := rec.Value("snoopy.camera.sources"); return n == 0 })
	if got := rec.Logs("connected"); len(got) != 2 || got[0].Attrs["uid"] == "" {
		t.Errorf("logs = %+v", got)
	}
}

func TestTelemetryOfStateAndMotion(t *testing.T) {
	in, rec := watched(t)
	src, who := newSource(in), &fakeSessions{}
	in.observe()
	d := newDirector(testConfig(t), src, who, func(bool) {}, in)
	now := time.Now()
	for _, tt := range []struct {
		s     *logind.Session
		err   error
		shot  bool
		state string
	}{
		{nil, nil, false, "no_session"},
		{nil, errors.New("gone"), false, "unknown"},
		{&logind.Session{UID: 1000, Name: "alex", Class: "user"}, nil, false, "waiting"},
		{&logind.Session{UID: 1000, Name: "alex", Class: "user"}, nil, true, "live"},
		{&logind.Session{UID: 1000, Name: "alex", Class: "user", LockedHint: true}, nil, false, "locked"},
	} {
		now = now.Add(time.Second)
		who.set(tt.s, tt.err)
		if tt.shot {
			src.seq++
			src.latest[1000] = picture{jpeg: screenshot(t, 640, 360, image.Rectangle{}), at: now, seq: src.seq}
		}
		d.step(now)
		rec.Want(1, "snoopy.camera.state") // one of them
		rec.Want(1, "snoopy.camera.state", attribute.String("state", tt.state))
	}
	rec.Want(1, "snoopy.camera.motion.events")
	if l := rec.Logs("showing the screen"); len(l) != 1 || l[0].Attrs["user"] != "alex" || l[0].Attrs["uid"] != "1000" {
		t.Errorf("logs = %+v", l)
	}
}

func TestTelemetryOfRTSP(t *testing.T) {
	in, rec := watched(t)
	port := testRTSPWith(t, in)
	in.observe()
	dial := func(password string) (*gortsplib.Client, error) {
		u, err := base.ParseURL(fmt.Sprintf("rtsp://viewer:%s@127.0.0.1:%d/main", password, port))
		if err != nil {
			t.Fatal(err)
		}
		tcp := gortsplib.ProtocolTCP
		c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &tcp}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		desc, _, err := c.Describe(u)
		if err == nil {
			err = c.SetupAll(desc.BaseURL, desc.Medias)
		}
		if err == nil {
			_, err = c.Play(nil)
		}
		return c, err
	}
	good, err := dial("hunter2")
	if err != nil {
		t.Fatal(err)
	}
	rec.Want(1, "snoopy.camera.rtsp.readers")
	if _, ok := rec.Value("snoopy.camera.auth.failures"); ok {
		t.Error("a right password counts as a failure")
	}
	bad, err := dial("wrong")
	if err == nil {
		t.Fatal("signed in with a wrong password")
	}
	bad.Close()
	rec.Want(1, "snoopy.camera.auth.failures", attribute.String("service", "rtsp"))
	good.Close()
	until(t, "the reader to leave", func() bool { n, _ := rec.Value("snoopy.camera.rtsp.readers"); return n == 0 })
	for _, l := range rec.Logs("RTSP") {
		if strings.Contains(l.Body, "127.0.0.1") {
			t.Errorf("a viewer's address in %q", l.Body)
		}
	}
}

func TestTelemetryOfDroppedFrames(t *testing.T) {
	in, rec := watched(t)
	s := &store{in: in, queue: make(chan saveFrame, 1)}
	for range 3 {
		s.add(saveFrame{})
	}
	rec.Want(2, "snoopy.camera.video.frames.dropped")
	if l := rec.Logs("too slow"); len(l) != 1 || l[0].Severity != "WARN" {
		t.Errorf("logs = %+v", l)
	}
}

// serveCamera serves the camera's HTTP side with a fixed picture.
func serveCamera(t *testing.T, in *instruments) (addr string) {
	t.Helper()
	dev := &onvif.Device{
		User: "viewer", Password: "hunter2", HTTPPort: freePort(t),
		H264Profile: func() string { return "High" },
		Snapshot:    func() ([]byte, error) { return []byte("jpeg"), nil },
		Web:         newWebAPI(func() ([]byte, error) { return []byte("jpeg"), nil }, in),
		Log:         in.log, OnRequest: in.onvifRequest, OnAuthFailed: in.authFailed, Wrap: in.http,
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
	return l.Addr().String()
}

func TestTelemetryOfONVIF(t *testing.T) {
	in, rec := watched(t)
	addr := serveCamera(t, in)
	call := func(path, ns, op string) {
		t.Helper()
		resp, err := http.Post("http://"+addr+path, "application/soap+xml", strings.NewReader(
			`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><`+op+` xmlns="`+ns+`"/></s:Body></s:Envelope>`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	const device = "http://www.onvif.org/ver10/device/wsdl"
	call("/onvif/device_service", device, "GetSystemDateAndTime")
	call("/onvif/device_service", device, "GetUsers")
	call("/onvif/someone-elses-path", device, "SendUsMoney")
	guess := http.Client{Transport: &digest.Transport{Base: http.DefaultTransport, Login: func(string) (string, string, bool) { return "viewer", "guess", true }}}
	if resp, err := guess.Get("http://" + addr + "/images/waiting.jpg"); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}

	until(t, "the requests", func() bool { n, _ := rec.Value("http.server.request.duration"); return n == 5 })
	kind := func(service, result string) []attribute.KeyValue {
		return []attribute.KeyValue{attribute.String("service", service), attribute.String("result", result)}
	}
	rec.Want(1, "snoopy.camera.onvif.requests", kind("device", "ok")...)
	rec.Want(2, "snoopy.camera.onvif.requests", kind("device", "unauthorized")...)
	rec.Want(1, "snoopy.camera.auth.failures", attribute.String("service", "http"))
	var got []string
	for _, s := range rec.AllSpans() {
		got = append(got, s.Name()+" "+telemetrytest.Attr(s, "snoopy.onvif.action")+" "+telemetrytest.Attr(s, "http.response.status_code"))
		for _, a := range s.Attributes() {
			if v := a.Value.String(); strings.Contains(v, "127.0.0.1") || strings.Contains(v, "SendUsMoney") || strings.Contains(v, "elses") {
				t.Errorf("%s: %s=%s", s.Name(), a.Key, v)
			}
		}
	}
	if want := []string{"POST /onvif/device_service GetSystemDateAndTime 200", "POST /onvif/device_service other 401", "POST other 401"}; !slices.Equal(got, want) {
		t.Errorf("spans = %q", got)
	}
	if keys := rec.AttributeKeys("http.server."); !slices.Equal(keys, []string{
		"http.request.method", "http.response.status_code", "http.route", "network.protocol.name", "network.protocol.version", "url.scheme",
	}) {
		t.Errorf("attributes of the HTTP metrics: %v", keys)
	}
}
