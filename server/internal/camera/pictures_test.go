package camera

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/remote/remotetest"
	"snoopy/internal/camera/clip"
	"snoopy/internal/camera/stills"
)

// TestKeepsWhatWasClassified: the picture that the remote model saw is saved,
// once however many activities it shows, and nothing about the answer.
func TestKeepsWhatWasClassified(t *testing.T) {
	t.Run("one activity", func(t *testing.T) { keepsWhatWasClassified(t, "gaming") })
	t.Run("two activities", func(t *testing.T) { keepsWhatWasClassified(t, "coding", "gaming") })
}

func keepsWhatWasClassified(t *testing.T, activities ...string) {
	s := remotetest.New(t, remotetest.Activity(activities...))
	in, rec := watched(t)
	cfg := testConfig(t)
	cfg.Activity, cfg.ActivityModel, cfg.ActivityInterval = ActivityRemote, t.TempDir(), 10*time.Millisecond
	cfg.ActivityRemote.URL, cfg.ActivityRemote.Key = s.URL, remotetest.Key
	keep, tidy, err := newStills(cfg, "1.2", in)
	if err != nil || keep == nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { tidy(ctx) })
	at := time.Now()
	m := newCanvas(1920, 1080)
	wg.Go(func() {
		classify(ctx, cfg, func() *activity.Frame {
			return &activity.Frame{Image: m, Rect: m.Rect, ID: 1, At: at, User: "alex"}
		}, keep, newOnDemand(0), in)
	})
	until(t, "samples", func() bool {
		n, _ := rec.Value("snoopy.camera.activity.skipped", attribute.String("reason", "unchanged"))
		return n >= 3
	})
	cancel()
	wg.Wait()
	rec.Want(1, "snoopy.camera.archive.frames.saved")
	got, b, err := stills.Library{Dir: cfg.FramesDir}.At(t.Context(), at, "alex", time.Second)
	if err != nil || got.At.Sub(at).Abs() > time.Millisecond {
		t.Fatalf("%v, %v", got, err)
	}
	rec.Want(float64(len(b)), "snoopy.camera.archive.frames.bytes")
	blocks := s.Requests()[0].Body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	sent, err := base64.StdEncoding.DecodeString(blocks[0].(map[string]any)["source"].(map[string]any)["data"].(string))
	if err != nil || !bytes.HasSuffix(b, sent[2:]) {
		t.Errorf("not the picture that was sent: %d and %d bytes, %v", len(b), len(sent), err)
	}
	host, _ := os.Hostname()
	if !bytes.Contains(b, []byte("user=alex service.instance.id="+host)) || !bytes.Contains(b, []byte("snoopy-camera 1.2")) || bytes.Contains(b, []byte("gaming")) || bytes.Contains(b, []byte("software_development")) {
		t.Error("EXIF data")
	}
	if bytes.Contains(sent, []byte("alex")) {
		t.Error("the user's name was sent")
	}
}

func TestStillOfTheLocalModel(t *testing.T) {
	m := newCanvas(1920, 1080)
	b, err := still(activity.Frame{Image: m, Rect: image.Rect(0, 60, 1920, 1020)}, nil, 1280, 720).JPEG()
	if err != nil {
		t.Fatal(err)
	}
	if c, err := jpeg.DecodeConfig(bytes.NewReader(b)); err != nil || c.Width != 1280 || c.Height != 640 {
		t.Errorf("%+v, %v", c, err)
	}
}

func TestStillsOnlyWithClassification(t *testing.T) {
	cfg := testConfig(t)
	in := testInstruments(t)
	for _, c := range []struct {
		mode      ActivityMode
		on, exist bool
		keep, run bool
	}{
		{ActivityLocal, true, false, true, true}, {ActivityOff, true, false, false, false}, {ActivityLocal, false, false, false, false},
		{ActivityOff, true, true, false, true}, {ActivityRemote, false, true, false, true}, // old ones are still deleted
	} {
		cfg.Activity, cfg.Frames, cfg.FramesDir = c.mode, c.on, filepath.Join(t.TempDir(), "frames")
		if c.exist {
			if err := os.Mkdir(cfg.FramesDir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		keep, run, err := newStills(cfg, "", in)
		if err != nil || (keep != nil) != c.keep || (run != nil) != c.run {
			t.Errorf("%+v: %v %v %v", c, keep != nil, run != nil, err)
		}
		if _, err := os.Stat(cfg.FramesDir); errors.Is(err, os.ErrNotExist) != (!c.keep && !c.exist) {
			t.Errorf("%+v: directory: %v", c, err)
		}
	}
}

// encoded returns real video: five pictures a second, a keyframe every two
// seconds.
func encoded(t *testing.T, seconds string) []accessUnit {
	t.Helper()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found")
	}
	names, err := availableEncoders(t.Context(), "ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	raw, err := exec.CommandContext(t.Context(), "ffmpeg", "-f", "lavfi", "-t", seconds, "-i", "testsrc=s=320x180:r=5", //nolint:gosec // test
		"-c:v", names[0], "-pix_fmt", "yuv420p", "-g", "10", "-bf", "0", "-f", "h264", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	var sp splitter
	return sp.push(raw)
}

// TestCutWhatWasSaved cuts a span out of two files of the store, and has
// ffmpeg decode it.
func TestCutWhatWasSaved(t *testing.T) {
	aus := encoded(t, "90")
	cfg := testConfig(t)
	cfg.VideoDir, cfg.VideoSegment = filepath.Join(t.TempDir(), "video"), time.Minute
	cfg.VideoDays = 0 // the files are written now, not in 2027
	s, err := newStore(cfg, func() {}, testInstruments(t))
	if err != nil {
		t.Fatal(err)
	}
	s.freeBytes = func(string) (uint64, error) { return 1 << 40, nil }
	start := time.Date(2027, 3, 5, 16, 0, 0, 123e6, time.Local)
	at := start
	for _, au := range aus[:420] {
		s.frame(saveFrame{au, at, "alex"})
		at = at.Add(200 * time.Millisecond)
	}
	s.close(at)
	if err := filepath.WalkDir(cfg.VideoDir, func(p string, _ os.DirEntry, _ error) error { return os.Chtimes(p, at, at) }); err != nil {
		t.Fatal(err)
	}
	l := clip.NewLibrary(cfg.VideoDir)
	list, err := l.Segments(t.Context(), start, at, "")
	if err != nil || len(list) != 2 || !list[0].Start.Equal(start) || !list[1].Start.Equal(start.Add(time.Minute)) || !list[0].End.Equal(list[1].Start) || !list[1].End.Equal(at) {
		t.Fatalf("%+v, %v", list, err)
	}
	c, err := l.Cut(t.Context(), start.Add(55*time.Second), start.Add(65*time.Second), "")
	if err != nil || !c.Start.Equal(start.Add(54*time.Second)) || !c.End.Equal(start.Add(66*time.Second)) || !c.Next.IsZero() {
		t.Fatalf("%+v, %v", c, err)
	}
	path := filepath.Join(t.TempDir(), "cut.mp4")
	f, err := os.Create(path) //nolint:gosec // test
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteTo(f); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-count_frames", "-show_entries", //nolint:gosec // test
		"stream=nb_read_frames:format=start_time,duration:format_tags=creation_time", "-of", "default=nw=1", path).CombinedOutput()
	if err != nil {
		t.Error(err)
	}
	for _, w := range []string{"nb_read_frames=60", "start_time=0.000000", "duration=12.000000", "creation_time=" + c.Start.Format("2006-01-02T15:04:05.000000Z")[:20]} {
		if !strings.Contains(string(out), w) {
			t.Errorf("no %s in\n%s", w, out)
		}
	}
	if strings.Contains(string(out), "error") {
		t.Errorf("%s", out)
	}
}
