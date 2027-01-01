//go:build cgo && onnx

package activity

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png"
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

// pb encodes protocol buffer fields: a string, bytes or message, or a number.
func pb(field int, v any) []byte {
	switch v := v.(type) {
	case int:
		return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3), uint64(v)) //nolint:gosec // small
	case string:
		return pb(field, []byte(v))
	case []byte:
		return append(binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3|2), uint64(len(v))), v...) //nolint:gosec // small
	}
	panic("unsupported")
}

// colourModel is an ONNX model without any weights: its embedding of a
// picture is the average of each channel.
func colourModel() []byte {
	node := func(op, in, out string) []byte {
		return pb(1, slices.Concat(pb(1, in), pb(2, out), pb(4, op)))
	}
	tensor := func(field int, name string, dims ...int) []byte {
		var shape []byte
		for _, d := range dims {
			shape = append(shape, pb(1, pb(1, d))...)
		}
		return pb(field, slices.Concat(pb(1, name), pb(2, pb(1, slices.Concat(pb(1, 1), pb(2, shape))))))
	}
	graph := slices.Concat(
		node("GlobalAveragePool", "pixels", "pooled"), node("Flatten", "pooled", "embedding"),
		pb(2, "colour"), tensor(11, "pixels", 1, 3, 32, 32), tensor(12, "embedding", 1, 3))
	return slices.Concat(pb(1, 8), pb(7, graph), pb(8, pb(2, 13)))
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
		c, info, err := Open(library, dir, Limits{Threshold: 0.5, Margin: 0.1})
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
			r, err := c.Classify(plain(rgb, 1))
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
	c, _, err := Open(testLibrary(t), colourDir(t), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	frames := []Frame{plain(color.RGBA{200, 10, 10, 255}, 1), plain(color.RGBA{10, 200, 10, 255}, 2)}
	run := func(n int) {
		for i := range n {
			if _, err := c.Classify(frames[i%2]); err != nil {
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
	if _, _, err := Open(filepath.Join(dir, "none.so"), dir, Limits{}); err == nil {
		t.Error("opened without a library")
	}
	m := testModel()
	m.Encoder, m.Input, m.Output = "broken.onnx", "pixels", "embedding"
	writeModel(t, dir, m, []byte("not a model"))
	if _, _, err := Open(library, dir, Limits{}); err == nil {
		t.Error("opened a broken model")
	}
	// A failure leaves nothing behind that stops the next attempt.
	c, _, err := Open(library, colourDir(t), Limits{})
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

func realModel(t testing.TB, l Limits) Classifier {
	dir := os.Getenv("SNOOPY_TEST_ACTIVITY_MODEL")
	if dir == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_MODEL is not set")
	}
	start, before := time.Now(), residentKB(t)
	c, info, err := Open(testLibrary(t), dir, l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	t.Logf("%s, ONNX Runtime %s: loaded in %v, %d MB more memory", info.Model, info.Runtime, time.Since(start), (residentKB(t)-before)>>10)
	return c
}

func envFloat(name string, v float64) float64 {
	if f, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil {
		return f
	}
	return v
}

// TestEvaluate prints how a model does on labelled pictures:
// SNOOPY_TEST_ACTIVITY_IMAGES has a directory for each activity.
func TestEvaluate(t *testing.T) {
	root := os.Getenv("SNOOPY_TEST_ACTIVITY_IMAGES")
	if root == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_IMAGES is not set")
	}
	l := Limits{Threshold: envFloat("SNOOPY_TEST_ACTIVITY_THRESHOLD", DefaultLimits.Threshold), Margin: envFloat("SNOOPY_TEST_ACTIVITY_MARGIN", DefaultLimits.Margin)}
	c := realModel(t, l)
	all := append(slices.Clone(Activities), Unknown)
	matrix := map[Activity]map[Activity]int{}
	n, right, rejected := 0, 0, 0
	for _, want := range all {
		files, _ := filepath.Glob(filepath.Join(root, string(want), "*"))
		matrix[want] = map[Activity]int{}
		for _, f := range files {
			r, err := c.Classify(Frame{Image: load(t, f), Rect: load(t, f).Rect})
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
				best := c.(*classifier).model.decide(lastEmbedding(c), Limits{})
				t.Logf("%s/%s: %s (best %s, %.2f, margin %.2f)", want, filepath.Base(f), r.Activity, best.Activity, r.Score, r.Margin)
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

func lastEmbedding(c Classifier) []float32 {
	return c.(*classifier).enc.(*session).out.GetData()
}

// load returns a picture as the camera would have it: a decoded JPEG.
func load(t testing.TB, path string) *image.YCbCr {
	f, err := os.Open(path) //nolint:gosec // a test picture
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	m, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(path, err)
	}
	even := image.Rect(0, 0, m.Bounds().Dx()&^1, m.Bounds().Dy()&^1)
	rgb := image.NewRGBA(even)
	draw.Draw(rgb, even, image.White, image.Point{}, draw.Src)
	draw.Draw(rgb, even, m, m.Bounds().Min, draw.Over)
	return jpegRoundTrip(t, rgb)
}

func jpegRoundTrip(t testing.TB, m image.Image) *image.YCbCr {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	d, err := jpeg.Decode(&b)
	if err != nil {
		t.Fatal(err)
	}
	return d.(*image.YCbCr)
}

// BenchmarkClassify measures the whole of a classification, and its model's
// part of it.
func BenchmarkClassify(b *testing.B) {
	c := realModel(b, Limits{})
	frames := []Frame{text(1920, 1080, 1), text(1920, 1080, 2)}
	var took []time.Duration
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		r, err := c.Classify(frames[i%2])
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
