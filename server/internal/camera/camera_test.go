package camera

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"snoopy/internal/attest/logind"
	"snoopy/internal/camera/frames"
)

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

var signIn = map[string]string{"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "hunter2"}

func TestParseConfig(t *testing.T) {
	c, err := ParseConfig(envOf(map[string]string{
		"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "hunter2", "SNOOPY_CAMERA_NAME": "Desk",
		"SNOOPY_CAMERA_SIZE": "1280x720", "SNOOPY_CAMERA_FPS": "2", "SNOOPY_CAMERA_DISCOVERY": "no",
	}), []string{"-fps", "3"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Width != 1280 || c.Height != 720 || c.FPS != 3 || c.Discovery || c.Name != "Desk" || c.Password != "hunter2" || c.ONVIFPort != 8000 {
		t.Errorf("config: %+v", c)
	}
	for _, args := range [][]string{
		{"-size", "big"},
		{"-size", "1921x1080"},
		{"-fps", "0"},
		{"-onvif-port", "8555"},
		{"-mac", "x"},
		{"-motion-percent", "0"},
		{"-motion-percent", "NaN"},
		{"-stale-after", "1s"},
		{"extra"},
	} {
		if _, err := ParseConfig(envOf(signIn), args, io.Discard); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	for _, env := range []map[string]string{{}, {"SNOOPY_CAMERA_USER": "viewer"}, {"SNOOPY_CAMERA_PASSWORD": "hunter2"}} {
		if _, err := ParseConfig(envOf(env), nil, io.Discard); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("sign-in %v: %v", env, err)
		}
	}
	var help bytes.Buffer
	if _, err := ParseConfig(envOf(signIn), []string{"-help"}, &help); !errors.Is(err, flag.ErrHelp) || strings.Contains(help.String(), "hunter2") {
		t.Errorf("help: %v\n%s", err, help.String())
	}
}

func TestExampleAndGuideNameEverySetting(t *testing.T) {
	example, err := os.ReadFile("../../camera.conf.example")
	if err != nil {
		t.Fatal(err)
	}
	guide, err := os.ReadFile("../../../docs/camera.md")
	if err != nil {
		t.Fatal(err)
	}
	var help bytes.Buffer
	_, _ = ParseConfig(envOf(nil), []string{"-help"}, &help)
	n := 0
	for _, line := range strings.Split(help.String(), "\n") {
		_, rest, ok := strings.Cut(line, "(env ")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, ")")
		n++
		if !bytes.Contains(example, []byte("#"+name+"=")) {
			t.Errorf("%s missing from camera.conf.example", name)
		}
		if !bytes.Contains(guide, []byte("`"+name+"`")) {
			t.Errorf("%s missing from docs/camera.md", name)
		}
	}
	if n < 14 {
		t.Errorf("only %d settings found", n)
	}
}

func TestDeviceID(t *testing.T) {
	p := filepath.Join(t.TempDir(), "machine-id")
	const id = "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(p, []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := deviceID(p)
	// Video recorders know the camera by this: it must never change.
	if want := "6a56cdfe-1242-8a98-9484-31a96a6d8776"; err != nil || a != want {
		t.Errorf("deviceID = %q, %v, want %q", a, err, want)
	}
	if err := os.WriteFile(p, []byte("uninitialized\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := deviceID(p); err == nil {
		t.Error("unset machine ID accepted")
	}
}

// screenshot is a w x h JPEG of a grey desktop with a white window.
func screenshot(t testing.TB, w, h int, window image.Rectangle) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(m, m.Rect, image.NewUniform(color.Gray{Y: 90}), image.Point{}, draw.Src)
	draw.Draw(m, window, image.White, image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func near(a byte, b int) bool { return int(a) > b-6 && int(a) < b+6 }

func TestDecodeOntoKeepsShape(t *testing.T) {
	for _, tt := range []struct {
		w, h int
		want image.Rectangle
	}{
		{1920, 1080, image.Rect(0, 0, 1920, 1080)},
		{1280, 800, image.Rect(96, 0, 1824, 1080)},
		{2560, 1440, image.Rect(0, 0, 1920, 1080)},
		{3440, 1440, image.Rect(0, 138, 1920, 940)},
		{1366, 768, image.Rect(0, 0, 1920, 1078)},
	} {
		c, r, err := decodeOnto(screenshot(t, tt.w, tt.h, image.Rect(0, 0, tt.w/2, tt.h)), 1920, 1080)
		if err != nil {
			t.Fatal(err)
		}
		if r != tt.want {
			t.Errorf("%dx%d is shown at %v, want %v", tt.w, tt.h, r, tt.want)
		}
		y := r.Min.Y + r.Dy()/2
		if l, right := c.Y[c.YOffset(r.Min.X+20, y)], c.Y[c.YOffset(r.Max.X-20, y)]; !near(l, 255) || !near(right, 90) {
			t.Errorf("%dx%d: left %d, right %d", tt.w, tt.h, l, right)
		}
		if r.Min.X > 0 && c.Y[c.YOffset(r.Min.X-2, y)] != 0 {
			t.Errorf("%dx%d: border is not black", tt.w, tt.h)
		}
	}
	for _, b := range [][]byte{nil, []byte("not a picture")} {
		if _, _, err := decodeOnto(b, 1920, 1080); err == nil {
			t.Error("unreadable picture accepted")
		}
	}
}

type fakeSessions struct {
	mu  sync.Mutex
	s   *logind.Session
	err error
}

func (f *fakeSessions) set(s *logind.Session, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.s, f.err = s, err
}

func (f *fakeSessions) ActiveSession(string) (*logind.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.s, f.err
}

func testConfig(t *testing.T) Config {
	t.Helper()
	c, err := ParseConfig(envOf(signIn), []string{"-name", "Desk", "-size", "640x360"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDirectorShowsOnlyTheUserOnTheScreen(t *testing.T) {
	src := newSource(t.Logf)
	who := &fakeSessions{}
	var motionNow bool
	d := newDirector(testConfig(t), src, who, func(b bool) { motionNow = b }, t.Logf)
	now := time.Now()
	send := func(uid uint32, b []byte) {
		src.seq++
		src.latest[uid] = picture{jpeg: b, at: now, seq: src.seq}
	}
	step := func() string {
		now = now.Add(time.Second)
		d.step(now)
		if d.picture().Rect.Dx() != 640 {
			t.Fatal("the picture changed size")
		}
		return d.msg
	}
	blank := screenshot(t, 640, 360, image.Rectangle{})
	send(1000, blank)
	send(1001, blank)

	alice := &logind.Session{UID: 1000, Class: "user", Active: true}
	for _, tt := range []struct {
		name string
		s    *logind.Session
		err  error
		want string
	}{
		{"no session", nil, nil, msgNobody},
		{"login screen", &logind.Session{UID: 42, Class: "greeter"}, nil, msgNobody},
		{"no logind", nil, errors.New("gone"), msgUnknown},
		{"user, before their recorder sends", alice, nil, msgWaiting},
		{"user", alice, nil, ""},
		{"locked", &logind.Session{UID: 1000, Class: "user", LockedHint: true}, nil, msgLocked},
		{"unlocked, only an old picture", alice, nil, msgWaiting},
		{"unlocked", alice, nil, ""},
		{"user without a recorder", &logind.Session{UID: 1002, Class: "user"}, nil, msgWaiting},
		{"user again", alice, nil, msgWaiting},
		{"user again, with a picture", alice, nil, ""},
	} {
		who.set(tt.s, tt.err)
		if tt.want == "" {
			send(1000, blank)
		}
		if got := step(); got != tt.want {
			t.Errorf("%s: shows %q, want %q", tt.name, got, tt.want)
		}
	}
	if !motionNow {
		t.Error("someone coming to the screen is not motion")
	}

	// A still screen is not motion; a changed one is.
	for range 40 {
		send(1000, screenshot(t, 640, 360, image.Rectangle{}))
		step()
	}
	if motionNow {
		t.Error("a still screen counts as motion")
	}
	send(1000, screenshot(t, 640, 360, image.Rect(100, 100, 200, 160)))
	if step(); !motionNow {
		t.Error("a new window is not motion")
	}
	// Another user's activity is not this screen's.
	for range 40 {
		send(1000, screenshot(t, 640, 360, image.Rect(100, 100, 200, 160)))
		send(1001, screenshot(t, 640, 360, image.Rect(int(src.seq%300), 0, 300, 300)))
		step()
	}
	if motionNow {
		t.Error("another user's activity counts as motion")
	}

	// An unreadable picture keeps the last one, and pictures that stop
	// coming are not shown for ever.
	send(1000, []byte("junk"))
	if got := step(); got != "" {
		t.Errorf("after an unreadable picture: %q", got)
	}
	now = now.Add(4 * time.Minute)
	if got := step(); got != msgNoPicture {
		t.Errorf("after the pictures stopped: %q", got)
	}
	who.set(&logind.Session{UID: 1002, Class: "user"}, nil)
	step()
	now = now.Add(settle)
	if got := step(); got != msgNoPicture {
		t.Errorf("a recorder that never came: %q", got)
	}
}

func TestSplitter(t *testing.T) {
	sc := []byte{0, 0, 0, 1}
	nal := func(b ...byte) []byte { return append(bytes.Clone(sc), b...) }
	stream := bytes.Join([][]byte{
		nal(0x67, 1, 2), nal(0x68, 3), nal(0x65, 0x88, 4), nal(0x65, 0x08, 5), // keyframe of two slices
		nal(0x41, 0x9a, 6),                                // frame
		nal(0x09, 0xf0), nal(0x06, 1), nal(0x41, 0x9a, 7), // delimiter, SEI, frame
		nal(0x41, 0x9a, 8),
	}, nil)
	for _, chunk := range []int{1, 3, len(stream)} {
		var s splitter
		var got []accessUnit
		for i := 0; i < len(stream); i += chunk {
			got = append(got, s.push(stream[i:min(i+chunk, len(stream))])...)
		}
		if len(got) != 3 || len(got[0].nals) != 4 || !got[0].key || len(got[1].nals) != 1 || got[1].key || len(got[2].nals) != 2 {
			t.Fatalf("chunks of %d: %v", chunk, got)
		}
		if sps, pps := got[0].params(); !bytes.Equal(sps, []byte{0x67, 1, 2}) || !bytes.Equal(pps, []byte{0x68, 3}) {
			t.Errorf("parameters %x %x", sps, pps)
		}
	}
}

func TestSourceLimits(t *testing.T) {
	s := newSource(t.Logf)
	for range maxPerUser {
		if !s.enter(1) {
			t.Fatal("refused too early")
		}
	}
	if s.enter(1) {
		t.Error("one user can take every connection")
	}
	if !s.enter(2) {
		t.Error("one user keeps another out")
	}
	s.latest[2] = picture{jpeg: []byte("x")}
	s.leave(2)
	if _, ok := s.newest(2); ok {
		t.Error("the picture outlives the recorder")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// TestCamera runs the whole service with a real ffmpeg: a recorder sends
// pictures, a player watches them.
func TestCamera(t *testing.T) {
	for _, p := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " not found")
		}
	}
	if _, err := availableEncoders(t.Context(), "ffmpeg"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	cfg := testConfig(t)
	cfg.FPS = 25 // so that players find out about the stream sooner
	cfg.Addr, cfg.ONVIFPort, cfg.RTSPPort, cfg.Discovery = "127.0.0.1", freePort(t), freePort(t), false
	cfg.Socket = filepath.Join(dir, "frames.sock")
	cfg.machineID = filepath.Join(dir, "machine-id")
	if err := os.WriteFile(cfg.machineID, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	who := &fakeSessions{}
	who.set(&logind.Session{UID: uint32(os.Getuid()), Class: "user"}, nil) //nolint:gosec // a uid

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, Options{Version: "test", Logf: t.Logf}, who) }()
	shot := screenshot(t, 640, 360, image.Rect(0, 0, 640, 180))
	go frames.Sender{
		Socket: cfg.Socket, Every: 100 * time.Millisecond, Retry: 100 * time.Millisecond, Logf: t.Logf,
		Latest: func() ([]byte, uint64) { return shot, uint64(time.Now().UnixMilli() / 500) }, //nolint:gosec // positive
	}.Run(ctx)

	url := func(pw string) string { return fmt.Sprintf("rtsp://viewer:%s@127.0.0.1:%d/main", pw, cfg.RTSPPort) }
	probe := func(pw string) (string, error) {
		pctx, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		out, err := exec.CommandContext(pctx, "ffprobe", "-v", "error", "-rtsp_transport", "tcp", "-analyzeduration", "500000", //nolint:gosec // test
			"-show_entries", "stream=codec_name,profile,width,height", "-of", "csv=p=0", url(pw)).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	var got string
	var err error
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if got, err = probe("hunter2"); err == nil {
			break
		}
	}
	if err != nil || got != "h264,High,640,360" {
		t.Fatalf("stream: %q, %v", got, err)
	}
	if out, err := probe("wrong"); err == nil {
		t.Errorf("watched with a wrong password: %s", out)
	}

	// What a player sees is the recorder's picture, then the reason there
	// is none.
	watch := func(want func(y []byte) bool) error {
		wctx, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		cmd := exec.CommandContext(wctx, "ffmpeg", "-v", "error", "-rtsp_transport", "tcp", "-analyzeduration", "500000", "-i", url("hunter2"), //nolint:gosec // test
			"-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		defer func() { stop(); _ = cmd.Wait() }()
		frame := make([]byte, 640*360)
		for {
			if _, err := io.ReadFull(out, frame); err != nil {
				return fmt.Errorf("not seen: %w", err)
			}
			if want(frame) {
				return nil
			}
		}
	}
	at := func(y []byte, row int) byte { return y[row*640+600] }
	if err := watch(func(y []byte) bool { return at(y, 20) > 225 && at(y, 300) > 70 && at(y, 300) < 110 }); err != nil {
		t.Errorf("the screen: %v", err)
	}
	who.set(nil, nil)
	if err := watch(func(y []byte) bool { return at(y, 20) < 50 && at(y, 300) < 50 }); err != nil {
		t.Errorf("the slate: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run: %v", err)
	}
}
