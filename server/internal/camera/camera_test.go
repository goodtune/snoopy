package camera

import (
	"bufio"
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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"snoopy/internal/attest/logind"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/frames"
	"snoopy/internal/digest"
	"snoopy/internal/telemetry"
)

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

var signIn = map[string]string{"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "hunter2"}

func TestParseConfig(t *testing.T) {
	c, err := ParseConfig(envOf(map[string]string{
		"SNOOPY_CAMERA_USER": "viewer", "SNOOPY_CAMERA_PASSWORD": "hunter2", "SNOOPY_CAMERA_NAME": "Desk",
		"SNOOPY_CAMERA_SIZE": "1280x720", "SNOOPY_CAMERA_FPS": "2", "SNOOPY_CAMERA_DISCOVERY": "no",
		"SNOOPY_CAMERA_ACTIVITY": "yes", "SNOOPY_CAMERA_ACTIVITY_INTERVAL": "10s", "SNOOPY_CAMERA_ACTIVITY_MARGIN": "0",
	}), []string{"-fps", "3"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Width != 1280 || c.Height != 720 || c.FPS != 3 || c.Discovery || c.Name != "Desk" || c.Password != "hunter2" || c.ONVIFPort != 8000 {
		t.Errorf("config: %+v", c)
	}
	if c.Activity != ActivityLocal || c.ActivityInterval != 10*time.Second || c.ActivityLimits.Threshold != nil || c.ActivityLimits.Margin == nil || *c.ActivityLimits.Margin != 0 {
		t.Errorf("activity: %+v", c)
	}
	if c, err := ParseConfig(envOf(signIn), nil, io.Discard); err != nil || c.Activity != ActivityOff || c.ActivityInterval != 5*time.Second || c.ActivityLimits != (activity.Overrides{}) || c.ActivityModel != "/var/lib/snoopy/activity" {
		t.Errorf("activity by default: %+v, %v", c, err)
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
		{"-activity-interval", "999ms"},
		{"-activity=maybe"},
		{"-activity", "remote"}, // it needs an equals sign
		{"-activity-threshold", "1.1"},
		{"-activity-threshold", "NaN"},
		{"-activity-margin", "-0.1"},
		{"-activity-model", "models"},
		{"-activity-library", ""},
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
	c, err := ParseConfig(envOf(signIn), []string{"-name", "Desk", "-size", "640x360", "-frames-dir", filepath.Join(t.TempDir(), "frames")}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDirectorShowsOnlyTheUserOnTheScreen(t *testing.T) {
	src := newSource(testInstruments(t))
	who := &fakeSessions{}
	var motionNow bool
	d := newDirector(testConfig(t), src, who, func(b bool) { motionNow = b }, testInstruments(t))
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
		// Only what is live may be classified.
		if f := d.screen.Load(); (f != nil) != (tt.want == "") || f != nil && f.ID != src.seq {
			t.Errorf("%s: to classify: %+v", tt.name, f)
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

// stopAndWait ends what runs in the background before the test returns: it
// logs to the test, which panics once the test is over.
func stopAndWait(t *testing.T, cancel func(), running *sync.WaitGroup) {
	t.Helper()
	cancel()
	done := make(chan struct{})
	go func() { defer close(done); running.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("still running after the test")
	}
}

// Two people are logged in, each with a recorder that stays connected while
// the other uses the computer. Only the one on the screen is shown.
func TestTwoRecorders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frames.sock")
	l, err := listenFrames(path)
	if err != nil {
		t.Fatal(err)
	}
	src := newSource(testInstruments(t))
	var uid atomic.Uint32 // of the next to connect
	src.peerUID = func(*net.UnixConn) (uint32, error) { return uid.Load(), nil }
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	defer func() {
		stopAndWait(t, cancel, &running)
		// serve does not wait for its connections, which log too.
		until(t, "the connections to end", func() bool { src.mu.Lock(); defer src.mu.Unlock(); return src.total == 0 })
	}()
	running.Go(func() { _ = src.serve(ctx, l) })

	// Alice's screen is grey, Bob's white.
	type desktop struct {
		shot []byte
		seq  atomic.Uint64
	}
	desks := map[uint32]*desktop{
		1000: {shot: screenshot(t, 640, 360, image.Rectangle{})},
		1001: {shot: screenshot(t, 640, 360, image.Rect(0, 0, 640, 360))},
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out waiting for " + what)
			}
		}
	}
	// record has uid's recorder send another picture.
	record := func(uid uint32) {
		t.Helper()
		before, _ := src.newest(uid)
		desks[uid].seq.Add(1)
		wait("a picture", func() bool { p, _ := src.newest(uid); return p.seq > before.seq })
	}
	for _, u := range []uint32{1000, 1001} {
		uid.Store(u)
		d := desks[u]
		sender := frames.Sender{
			Socket: path, Every: time.Millisecond, Retry: 10 * time.Millisecond, Log: telemetry.Logf(t.Logf),
			Latest: func() ([]byte, uint64) { return d.shot, d.seq.Load() },
		}
		running.Go(func() { sender.Run(ctx) })
		record(u)
	}

	who := &fakeSessions{}
	dir := newDirector(testConfig(t), src, who, func(bool) {}, testInstruments(t))
	alice := &logind.Session{UID: 1000, Class: "user"}
	bob := &logind.Session{UID: 1001, Class: "user"}
	lockedBob := &logind.Session{UID: 1001, Class: "user", LockedHint: true}
	const grey, white = 90, 255
	for _, tt := range []struct {
		name  string
		s     *logind.Session
		sends uint32 // whose recorder has a new picture
		want  string
		y     int
	}{
		{"alice on the screen, bob's session locked", alice, 1000, "", grey},
		{"bob's recorder sends all the same", alice, 1001, "", grey},
		{"switched to bob's lock screen", lockedBob, 1000, msgLocked, 0},
		{"bob has unlocked, his last picture is old", bob, 1000, msgWaiting, 0},
		{"bob records again", bob, 1001, "", white},
		{"alice's recorder sends all the same", bob, 1000, "", white},
		{"back to alice, her last picture is old", alice, 1001, msgWaiting, 0},
		{"alice", alice, 1000, "", grey},
	} {
		who.set(tt.s, nil)
		if tt.want == "" {
			dir.step(time.Now()) // sees who is on the screen before the picture is taken
		}
		record(tt.sends)
		dir.step(time.Now())
		y := dir.picture().Y[180*dir.picture().YStride+320]
		if dir.msg != tt.want || tt.want == "" && !near(y, tt.y) {
			t.Errorf("%s: shows %q, brightness %d; want %q, %d", tt.name, dir.msg, y, tt.want, tt.y)
		}
		if s := *dir.subject.Load(); s.screen != (tt.want == "") || s.uid != tt.s.UID {
			t.Errorf("%s: video is saved for %+v", tt.name, s)
		}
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
	s := newSource(testInstruments(t))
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
	cfg.VideoDir = filepath.Join(dir, "video")
	cfg.stateDir = dir
	cfg.Activity, cfg.ActivityModel = ActivityLocal, dir // there is no model: nothing else may suffer
	cfg.machineID = filepath.Join(dir, "machine-id")
	if err := os.WriteFile(cfg.machineID, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	who := &fakeSessions{}
	who.set(&logind.Session{UID: uint32(os.Getuid()), Name: "alex", Class: "user"}, nil) //nolint:gosec // a uid

	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	defer stopAndWait(t, cancel, &running)
	done := make(chan error, 1)
	running.Go(func() { done <- run(ctx, cfg, Options{Version: "test", Telemetry: testInstruments(t).Telemetry}, who) })
	shot := screenshot(t, 640, 360, image.Rect(0, 0, 640, 180))
	saved := make(chan struct{}, 100)
	sender := frames.Sender{
		OnSaved: func() { saved <- struct{}{} },
		Socket:  cfg.Socket, Every: 100 * time.Millisecond, Retry: 100 * time.Millisecond, Log: telemetry.Logf(t.Logf),
		Latest: func() ([]byte, uint64) { return shot, uint64(time.Now().UnixMilli() / 500) }, //nolint:gosec // positive
	}
	running.Go(func() { sender.Run(ctx) })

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

	// What snoopy-hub sees.
	hub := func(pw, path string) (*http.Response, error) {
		c := http.Client{Transport: &digest.Transport{Base: http.DefaultTransport, Login: func(string) (string, string, bool) { return "viewer", pw, true }}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", cfg.ONVIFPort, path), nil)
		return c.Do(req)
	}
	if r, err := hub("wrong", "/sse/image"); err != nil || r.StatusCode != http.StatusUnauthorized {
		t.Errorf("pictures for a wrong password: %v, %v", r, err)
	} else {
		_ = r.Body.Close()
	}
	if r, err := hub("hunter2", "/sse/image"); err != nil || r.StatusCode != http.StatusOK {
		t.Errorf("events: %v, %v", r, err)
	} else {
		names := map[string]bool{}
		sc := bufio.NewScanner(r.Body)
		for len(names) < 2 && sc.Scan() {
			name, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			names[name] = true
			i, err := hub("hunter2", name)
			if err != nil {
				t.Fatal(err)
			}
			if c, err := jpeg.DecodeConfig(i.Body); err != nil || c.Width != 640 {
				t.Errorf("%s: %v, %v", name, c, err)
			}
			_ = i.Body.Close()
		}
		_ = r.Body.Close()
		if len(names) != 2 {
			t.Errorf("events: %v", names)
		}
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
	for len(saved) > 0 {
		<-saved
	}
	select {
	case <-saved:
	case <-time.After(20 * time.Second):
		t.Error("the recorder is not told that its video is saved")
	}
	who.set(nil, nil)
	if err := watch(func(y []byte) bool { return at(y, 20) < 50 && at(y, 300) < 50 }); err != nil {
		t.Errorf("the slate: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run: %v", err)
	}
	if v, _ := filepath.Glob(filepath.Join(cfg.VideoDir, "*_alex.mp4")); len(v) != 1 {
		t.Errorf("saved video: %v", v)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "recent-users.json")); fi == nil {
		t.Error("who used the computer is not remembered")
	}
}

func TestDashboard(t *testing.T) {
	root := t.TempDir()
	write := func(name, s string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dev := "Inter-| Receive\n face |bytes packets\n    lo: 9999 1 0 0 0 0 0 0 9999 1 0 0 0 0 0 0\n  eno1: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n veth1: 777777 1 0 0 0 0 0 0 7777777 1 0 0 0 0 0 0\n"
	write("proc/uptime", "273840.12 100000.00\n")
	write("proc/loadavg", "0.42 0.35 0.30 1/900 12345\n")
	write("proc/stat", "cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 1 0 1 8 0\ncpu1 1 0 1 8 0\nintr 5\n")
	write("proc/meminfo", "MemTotal:       16000000 kB\nMemFree:         1000000 kB\nMemAvailable:   12000000 kB\n")
	write("proc/net/dev", fmt.Sprintf(dev, 5000000, 1000000))
	write("sys/class/net/eno1/device/vendor", "x")
	write("sys/class/hwmon/hwmon0/temp1_input", "47000\n")
	write("sys/class/hwmon/hwmon1/temp1_input", "255000\n") // not connected
	now := time.Date(2027, 3, 5, 18, 0, 0, 0, time.UTC)
	c := collector{root: root}
	if m := c.collect(now); m.cpu != -1 || m.rx != 0 {
		t.Errorf("rates from one reading: %+v", m)
	}
	write("proc/stat", "cpu  150 0 150 900 0 0 0 0 0 0\ncpu0 1 0 1 8 0\ncpu1 1 0 1 8 0\n")
	write("proc/net/dev", fmt.Sprintf(dev, 15000000, 2000000))
	m := c.collect(now.Add(10 * time.Second))
	if m.cpu != 0.5 || m.cores != 2 || m.temp != 47 || m.rx != 1e6 || m.tx != 1e5 || m.memUsed != 4000000<<10 || m.uptime.Hours() < 76 || m.diskTotal == 0 {
		t.Errorf("metrics: %+v", m)
	}
	for in, want := range map[uint64]string{0: "0 B", 999: "999 B", 1500: "1.5 kB", 4096000000: "4.1 GB", 999999: "1.0 MB"} {
		if got := size(in); got != want {
			t.Errorf("size(%d) = %q, want %q", in, got, want)
		}
	}
	if got := span(m.uptime); got != "3 days 4 hours" {
		t.Errorf("span = %q", got)
	}
	visits := []visit{
		{"alex", now.Add(-50 * time.Hour), now.Add(-48 * time.Hour)},
		{"a-very-long-user-name", now.Add(-3 * time.Hour), now.Add(-time.Hour)},
	}
	pic := dashboard(1920, 1080, msgNobody, "Homework first", panels, m, visits, now)
	if p := os.Getenv("DASHBOARD_JPEG"); p != "" { // to look at it
		stamp(pic, "Desk  2027-03-05 18:00:00")
		b, _ := jpegOf(pic)
		_ = os.WriteFile(p, b, 0o600)
	}
	// Nothing known, a tiny picture and no panels must not break it.
	dashboard(320, 180, msgLocked, "", panels, metrics{cpu: -1}, nil, now)
	dashboard(640, 360, msgLocked, "", nil, metrics{}, nil, now)
}

func TestVisitors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v.json")
	now := time.Date(2027, 3, 5, 16, 0, 0, 0, time.UTC)
	v := loadVisitors(p, telemetry.Logf(t.Logf))
	for range 120 {
		v.seen("alex", now)
		now = now.Add(time.Second)
	}
	v.seen("sam", now)
	v = loadVisitors(p, telemetry.Logf(t.Logf)) // a restart
	v.seen("sam", now.Add(time.Minute))
	v.seen("sam", now.Add(time.Hour))
	if len(v.list) != 3 || v.list[0].User != "alex" || v.list[0].To.Sub(v.list[0].From) < time.Minute || v.list[1].To.Sub(v.list[1].From) != time.Minute {
		t.Errorf("%+v", v.list)
	}
}

func TestIdleIsNotMotion(t *testing.T) {
	src := newSource(testInstruments(t))
	who := &fakeSessions{}
	events := 0
	motionNow := false
	d := newDirector(testConfig(t), src, who, func(b bool) { motionNow = b; events++ }, testInstruments(t))
	now := time.Now()
	step := func() { now = now.Add(time.Second); d.step(now) }
	alice := logind.Session{UID: 1000, Name: "alice", Class: "user"}
	who.set(&alice, nil)
	step()
	src.latest[1000] = picture{jpeg: screenshot(t, 640, 360, image.Rectangle{}), at: now.Add(time.Second), seq: 1}
	step()
	if s := *d.subject.Load(); !motionNow || s.user != "alice" || !s.screen {
		t.Fatalf("motion %v, subject %+v", motionNow, s)
	}
	locked := alice
	locked.LockedHint = true
	who.set(&locked, nil)
	step()
	if motionNow {
		t.Error("motion goes on after the screen is locked")
	}
	first, before := d.picture(), events
	for range 120 {
		step()
		if s := *d.subject.Load(); s.user != "" {
			t.Fatalf("saving video of %+v", s)
		}
	}
	if events != before {
		t.Error("the dashboard counts as motion")
	}
	if d.picture() == first {
		t.Error("the dashboard is not updated")
	}
}

func TestStore(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found")
	}
	names, err := availableEncoders(t.Context(), "ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	// Forty seconds of real video.
	args := append([]string{"-f", "lavfi", "-t", "40", "-i", "testsrc=s=320x180:r=5"}, "-c:v", names[0], "-pix_fmt", "yuv420p", "-g", "10", "-bf", "0", "-f", "h264", "pipe:1")
	raw, err := exec.CommandContext(t.Context(), "ffmpeg", args...).Output() //nolint:gosec // test
	if err != nil {
		t.Fatal(err)
	}
	var sp splitter
	aus := sp.push(raw)
	if len(aus) < 190 {
		t.Fatalf("%d frames", len(aus))
	}
	cfg := testConfig(t)
	cfg.VideoDir = filepath.Join(t.TempDir(), "video")
	saved := 0
	s, err := newStore(cfg, func() { saved++ }, testInstruments(t))
	if err != nil {
		t.Fatal(err)
	}
	s.freeBytes = func(string) (uint64, error) { return 1 << 40, nil }
	at := time.Date(2027, 3, 5, 16, 0, 0, 0, time.UTC)
	feed := func(user string, aus []accessUnit) {
		for _, au := range aus {
			s.frame(saveFrame{au, at, user})
			at = at.Add(200 * time.Millisecond)
		}
	}
	feed("alex", aus[:100])
	feed("", aus[100:120]) // locked
	feed("sam/../x", aus[120:190])
	s.close(at)
	files, _ := filepath.Glob(filepath.Join(cfg.VideoDir, "*"))
	if len(files) != 2 || filepath.Base(files[0]) != "2027-03-05_16-00-00_alex.mp4" || filepath.Base(files[1]) != "2027-03-05_16-00-24_sam-..-x.mp4" {
		t.Fatalf("files %v", files)
	}
	if saved < 4 {
		t.Errorf("reported as saved %d times", saved)
	}
	for i, want := range []string{"100", "70"} {
		out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-count_frames", "-show_entries", //nolint:gosec // test
			"stream=nb_read_frames,duration", "-of", "csv=p=0", files[i]).CombinedOutput()
		if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), want) {
			t.Errorf("%s: %s, %v; want %s frames", files[i], out, err, want)
		}
		if fi, _ := os.Stat(files[i]); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v", files[i], fi.Mode())
		}
	}
	if fi, _ := os.Stat(cfg.VideoDir); fi.Mode().Perm() != 0o700 {
		t.Errorf("directory mode %v", fi.Mode())
	}

	// Age and space.
	old := at.Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(files[0], old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(files[1], at, at); err != nil {
		t.Fatal(err)
	}
	s.tidy(at)
	if _, err := os.Stat(files[0]); err == nil {
		t.Error("old video is kept")
	}
	if _, err := os.Stat(files[1]); err != nil {
		t.Error("new video is gone")
	}
	s.freeBytes = func(string) (uint64, error) { return 1 << 30, nil }
	s.tidy(at)
	if left, _ := filepath.Glob(filepath.Join(cfg.VideoDir, "*")); len(left) != 0 || !s.outOfSpace {
		t.Errorf("nearly full: %v left, stopped %v", left, s.outOfSpace)
	}
	feed("alex", aus[:20])
	if left, _ := filepath.Glob(filepath.Join(cfg.VideoDir, "*")); len(left) != 0 {
		t.Error("saving on a full disk")
	}
	s.freeBytes = func(string) (uint64, error) { return 1 << 40, nil }
	at = at.Add(tidyEvery)
	feed("alex", aus[:20])
	if s.f == nil {
		t.Error("not saving again when there is room")
	}
	s.close(at)
}
