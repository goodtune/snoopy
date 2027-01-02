//go:build cgo && onnx

package activity

import (
	"image/color"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "golang.org/x/image/webp"

	"snoopy/internal/camera/activity/activitytest"
)

// These tests need ONNX Runtime (SNOOPY_TEST_ACTIVITY_LIBRARY, an absolute
// path; scripts/fetch-onnxruntime.sh gets it). Those of a real model also
// need its directory (SNOOPY_TEST_ACTIVITY_MODEL).

func testLibrary(t testing.TB) string {
	l := os.Getenv("SNOOPY_TEST_ACTIVITY_LIBRARY")
	if l == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_LIBRARY is not set")
	}
	return l
}

// colourModel is an ONNX model without any weights: its embedding of a
// picture is the average of each channel.
func colourModel() []byte {
	return activitytest.Model(
		activitytest.Node("GlobalAveragePool", []string{"pixels"}, []string{"pooled"}),
		activitytest.Node("Flatten", []string{"pooled"}, []string{"embedding"}),
		activitytest.Input("pixels", 1, 1, 3, 32, 32), activitytest.Output("embedding", 1, 1, 3))
}

func colourDir(t testing.TB) string {
	dir := t.TempDir()
	m := testModel()
	m.Encoder, m.Input, m.Output = "colour.onnx", "pixels", "embedding"
	writeModel(t, dir, m, colourModel())
	return dir
}

func TestONNX(t *testing.T) {
	library, dir := testLibrary(t), colourDir(t)
	for range 2 { // it can be opened again
		c, info, err := Open(library, dir, Overrides{share(0.5), share(0.1)})
		if err != nil {
			t.Fatal(err)
		}
		if info.Model != "test" || info.Runtime == "" {
			t.Errorf("info: %+v", info)
		}
		for a, rgb := range map[Activity]color.RGBA{
			Gaming: {255, 0, 0, 255}, Terminal: {0, 255, 0, 255}, WebBrowsing: {0, 0, 255, 255},
			Unknown: {128, 128, 128, 255},
		} {
			r, err := c.Classify(t.Context(), plain(rgb, 1))
			if err != nil || r.Activity != a || r.Inference <= 0 {
				t.Errorf("%v: %+v, %v; want %s", rgb, r, err, a)
			}
		}
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestONNXKeepsItsMemory(t *testing.T) {
	c, _, err := Open(testLibrary(t), colourDir(t), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	frames := []Frame{plain(color.RGBA{200, 10, 10, 255}, 1), plain(color.RGBA{10, 200, 10, 255}, 2)}
	run := func(n int) {
		for i := range n {
			if _, err := c.Classify(t.Context(), frames[i%2]); err != nil {
				t.Fatal(err)
			}
		}
	}
	run(200)
	rss, goroutines := residentKB(t), runtime.NumGoroutine()
	run(5000)
	if got := residentKB(t); got > rss+8<<10 {
		t.Errorf("memory grew from %d to %d kB", rss, got)
	}
	if got := runtime.NumGoroutine(); got > goroutines {
		t.Errorf("goroutines grew from %d to %d", goroutines, got)
	}
}

func TestONNXUnusable(t *testing.T) {
	library := testLibrary(t)
	dir := colourDir(t)
	if _, _, err := Open(filepath.Join(dir, "none.so"), dir, Overrides{}); err == nil {
		t.Error("opened without a library")
	}
	m := testModel()
	m.Encoder, m.Input, m.Output = "broken.onnx", "pixels", "embedding"
	writeModel(t, dir, m, []byte("not a model"))
	if _, _, err := Open(library, dir, Overrides{}); err == nil {
		t.Error("opened a broken model")
	}
	// A failure leaves nothing behind that stops the next attempt.
	c, _, err := Open(library, colourDir(t), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

func residentKB(t testing.TB) int {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skip(err)
	}
	_, rest, _ := strings.Cut(string(b), "VmRSS:")
	n, err := strconv.Atoi(strings.Fields(rest)[0])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func realModel(t testing.TB, o Overrides) Classifier {
	dir := os.Getenv("SNOOPY_TEST_ACTIVITY_MODEL")
	if dir == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_MODEL is not set")
	}
	start, before := time.Now(), residentKB(t)
	c, info, err := Open(testLibrary(t), dir, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	t.Logf("%s, ONNX Runtime %s: loaded in %v, %d MB more memory", info.Model, info.Runtime, time.Since(start), (residentKB(t)-before)>>10)
	return c
}

func share(v float64) *float64 { return &v }

func envFloat(name string) *float64 {
	if f, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil {
		return &f
	}
	return nil
}

// TestEvaluate prints how a model does on labelled pictures:
// SNOOPY_TEST_ACTIVITY_IMAGES has a directory for each activity.
func TestEvaluate(t *testing.T) {
	root := os.Getenv("SNOOPY_TEST_ACTIVITY_IMAGES")
	if root == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_IMAGES is not set")
	}
	c := realModel(t, Overrides{envFloat("SNOOPY_TEST_ACTIVITY_THRESHOLD"), envFloat("SNOOPY_TEST_ACTIVITY_MARGIN")})
	all := append(slices.Clone(Activities[:]), Unknown)
	matrix := map[Activity]map[Activity]int{}
	n, right, rejected := 0, 0, 0
	for _, want := range all {
		files, _ := filepath.Glob(filepath.Join(root, string(want), "*"))
		matrix[want] = map[Activity]int{}
		for _, f := range files {
			r, err := c.Classify(t.Context(), load(t, f))
			if err != nil {
				t.Fatal(f, err)
			}
			matrix[want][r.Activity]++
			n++
			switch r.Activity {
			case want:
				right++
			case Unknown:
				rejected++
			}
			if testing.Verbose() && r.Activity != want {
				best := Activities[slices.Index(r.Scores[:], r.Score)]
				t.Logf("%s/%s: %s (best %s, %.2f, margin %.2f)", want, filepath.Base(f), r.Activity, best, r.Score, r.Margin)
			}
		}
	}
	var b strings.Builder
	for _, want := range all {
		b.WriteString("\n" + string(want) + strings.Repeat(" ", 22-len(want)))
		for _, got := range all {
			b.WriteString(strings.Repeat(" ", 4-len(strconv.Itoa(matrix[want][got]))) + strconv.Itoa(matrix[want][got]))
		}
	}
	t.Logf("%d pictures: %d right, %d unknown, %d wrong (columns in the order of the rows)%s", n, right, rejected, n-right-rejected, b.String())
}

// load returns a picture as the camera would have it.
func load(t testing.TB, path string) Frame {
	b, err := os.ReadFile(path) //nolint:gosec // a test picture
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodePicture(b)
	if err != nil {
		t.Fatal(path, err)
	}
	f, err := FrameOf(m)
	if err != nil {
		t.Fatal(path, err)
	}
	return f
}

// BenchmarkClassify measures the whole of a classification, and its model's
// part of it.
func BenchmarkClassify(b *testing.B) {
	c := realModel(b, Overrides{})
	frames := []Frame{text(1920, 1080, 1), text(1920, 1080, 2)}
	var took []time.Duration
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		r, err := c.Classify(b.Context(), frames[i%2])
		if err != nil {
			b.Fatal(err)
		}
		took = append(took, r.Inference)
		i++
	}
	slices.Sort(took)
	at := func(q float64) float64 {
		return float64(took[int(math.Min(q*float64(len(took)), float64(len(took)-1)))]) / 1e6
	}
	b.ReportMetric(at(0.5), "p50-ms/inference")
	b.ReportMetric(at(0.95), "p95-ms/inference")
}
