package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"snoopy/internal/camera/frames"
)

// gnomeLikeWebM writes a VP8 WebM the way GNOME Shell's software screencast
// pipeline does: keyframes disabled (one keyframe, the first frame), written
// live (no duration, no cues).
func gnomeLikeWebM(t *testing.T, path string, seconds int) {
	t.Helper()
	ff(t, "-f", "lavfi", "-i", "testsrc=size=320x240:rate=10", "-t", strconv.Itoa(seconds),
		"-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "16", "-static-thresh", "1000",
		"-g", "100000", "-auto-alt-ref", "0", "-lag-in-frames", "0", "-b:v", "300k",
		"-f", "webm", "-live", "1", path)
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=flags", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	if k := strings.Count(string(out), "K"); k != 1 {
		t.Fatalf("test recording has %d keyframes, want 1 like GNOME's", k)
	}
}

func ff(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", append([]string{"-loglevel", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
	}
}

// selectedFrames decodes path with the follower's filter and returns the
// JPEGs it emits.
func selectedFrames(t *testing.T, path string) [][]byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	var frames [][]byte
	// Same command as decode, over the finished file.
	cmd := exec.CommandContext(ctx, "ffmpeg", decoderArgs(time.Second)...)
	cmd.Stdin = in
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := readJPEGs(bytes.NewReader(out), maxFrameBytes, func(b []byte) { frames = append(frames, b) }); err != nil {
		t.Fatal(err)
	}
	return frames
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestFollowerShowsNewestFrameOfGrowingGNOMERecording is the regression test
// for the live view showing the first frame of the segment: with a single
// keyframe per segment only a decoder that follows the file can produce the
// current frame.
func TestFollowerShowsNewestFrameOfGrowingGNOMERecording(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "source.webm")
	gnomeLikeWebM(t, src, 12)
	full, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	// The whole recording's selected frames; the follower must end on the
	// last one, and pass through later ones as the file grows.
	f := &frameFollower{ffmpeg: "ffmpeg", every: time.Second, poll: 50 * time.Millisecond, logf: t.Logf}
	want := selectedFrames(t, src)
	if len(want) < 10 {
		t.Fatalf("reference produced %d frames", len(want))
	}

	rec := filepath.Join(dir, "recording.webm")
	out, err := os.Create(rec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	third := len(full) / 3
	if _, err := out.Write(full[:third]); err != nil {
		t.Fatal(err)
	}

	f.current = func() string { return rec }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitUntil(t, "a first frame", func() bool { b, _ := f.Latest(); return b != nil })
	early, _ := f.Latest()

	// GNOME keeps appending.
	for off := third; off < len(full); off += 4096 {
		if _, err := out.Write(full[off:min(off+4096, len(full))]); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	last := want[len(want)-1]
	waitUntil(t, "the newest frame", func() bool { b, _ := f.Latest(); return bytes.Equal(b, last) })
	if bytes.Equal(early, last) || bytes.Equal(last, want[0]) {
		t.Fatal("the picture did not move on as the recording grew")
	}
}

func TestFollowerFollowsWhatIsAnnounced(t *testing.T) {
	var mu sync.Mutex
	var started []string
	running := 0
	var rec currentRecording
	f := &frameFollower{
		poll: 5 * time.Millisecond, logf: t.Logf, current: rec.Path,
		follow: func(ctx context.Context, path string) {
			mu.Lock()
			started = append(started, path)
			running++
			mu.Unlock()
			<-ctx.Done()
			mu.Lock()
			running--
			mu.Unlock()
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	for i, p := range []string{"", "a", "b", "c"} {
		if p != "" {
			rec.Set(p)
		}
		waitUntil(t, "the follower of "+p, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(started) == i && running == min(i, 1)
		})
	}
	cancel()
	<-done
	if got := strings.Join(started, ","); got != "a,b,c" || running != 0 {
		t.Fatalf("followed %s, %d still running", got, running)
	}
}

// TestNoOldRecordingIsShown is the regression test for the picture of an
// earlier login being shown, and saved by others, as live: recordings that
// snoopy did not start are never opened, however new they look. It runs the
// whole path from the record loop to the image cache and the frame hub.
func TestNoOldRecordingIsShown(t *testing.T) {
	requireMedia(t)
	logs := captureLog(t)
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "source.webm")
	gnomeLikeWebM(t, src, 12)
	video, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, mod time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, video, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	// Written later than anything that follows, as after a clock change.
	write("old.webm", time.Now().Add(time.Hour))

	cache, err := newImageCache(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	hub := newFrameHub()
	sent, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	// snoopy-camera, which would save an old picture as new video.
	socket := filepath.Join(t.TempDir(), "frames.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var connected, pictures atomic.Int32
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		connected.Add(1)
		for {
			if _, err := frames.Read(conn); err != nil {
				return
			}
			pictures.Add(1)
		}
	}()
	var rec currentRecording
	a, b, _ := newFakePair()
	answer := slowShell(t, a, b)
	a.file, b.file = filepath.Join(dir, "a.webm"), filepath.Join(dir, "b.webm")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		startScreenCaptureLoop(ctx, cache, newSSEBroadcaster(), hub, 20*time.Millisecond, rec.Path, func() bool { return false }, socket, nil)
	}()
	defer func() { cancel(); <-done }()
	stop := runLoop(t, loopConfig{segment: 3 * time.Second, healthCheck: time.Hour, onRecording: rec.Set}, a, b)

	waitFor(t, time.Second, "the request to record", func() bool { return attempts(a) == 1 })
	time.Sleep(1500 * time.Millisecond) // more than one poll
	if got := cache.getLatest(); got != "waiting.jpg" {
		t.Errorf("image %s before the first recording", got)
	}
	select {
	case <-sent:
		t.Error("a frame was sent before the first recording")
	default:
	}

	if c, n := connected.Load(), pictures.Load(); c != 1 || n != 0 {
		t.Errorf("snoopy-camera: %d connections, %d pictures before the first recording", c, n)
	}

	write("a.webm", time.Now())
	answer(nil)
	waitUntil(t, "a picture", func() bool { return cache.getLatest() != "waiting.jpg" })
	waitUntil(t, "a picture for snoopy-camera", func() bool { return pictures.Load() > 0 })
	waitFor(t, 10*time.Second, "the next segment's request", func() bool { return attempts(b) == 1 })
	write("b.webm", time.Now())
	answer(nil)
	waitFor(t, 10*time.Second, "the next segment", func() bool { return logs.count("Following b.webm") == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := logs.count("Following"); n != 2 || logs.count("Following a.webm") != 1 {
		t.Errorf("%d recordings followed, want a.webm and b.webm", n)
	}
}

func testJPEG(t *testing.T, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestReadJPEGs(t *testing.T) {
	a := testJPEG(t, color.RGBA{255, 0, 0, 255})
	b := testJPEG(t, color.RGBA{0, 0, 255, 255})
	// c has a comment segment containing FF D9, which is not an EOI.
	c := append([]byte{0xFF, 0xD8, 0xFF, 0xFE, 0x00, 0x06, 'x', 0xFF, 0xD9, 'y'}, testJPEG(t, color.White)[2:]...)
	var got [][]byte
	if err := readJPEGs(bytes.NewReader(bytes.Join([][]byte{a, b, c}, nil)), maxFrameBytes, func(img []byte) { got = append(got, img) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !bytes.Equal(got[0], a) || !bytes.Equal(got[1], b) || !bytes.Equal(got[2], c) {
		t.Fatalf("split into %d images", len(got))
	}
	for _, img := range got {
		if _, err := jpeg.Decode(bytes.NewReader(img)); err != nil {
			t.Fatalf("split image does not decode: %v", err)
		}
	}
	if err := readJPEGs(bytes.NewReader(nil), maxFrameBytes, func([]byte) {}); err != nil {
		t.Fatalf("empty stream: %v", err)
	}
	if err := readJPEGs(bytes.NewReader(a[:len(a)-10]), maxFrameBytes, func([]byte) {}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream: %v", err)
	}
	if err := readJPEGs(bytes.NewReader(a), 100, func([]byte) {}); err == nil {
		t.Fatal("oversized image accepted")
	}
}

func TestTailFileFollowsAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grow")
	w, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	r, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	var mu sync.Mutex
	var got bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- tailFile(ctx, writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return got.Write(p)
		}), r, 5*time.Millisecond)
	}()
	for _, s := range []string{"one ", "two ", "three"} {
		_, _ = w.WriteString(s)
		time.Sleep(20 * time.Millisecond)
	}
	waitUntil(t, "all appends", func() bool { mu.Lock(); defer mu.Unlock(); return got.String() == "one two three" })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("tailFile: %v", err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
