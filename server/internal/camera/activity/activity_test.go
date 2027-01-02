package activity

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// testModel tells colours apart: red, green and blue are activities, and
// the others point away from every colour.
func testModel() *Model {
	s := float32(1 / math.Sqrt(3))
	away := []float32{-s, -s, -s}
	return &Model{
		Name: "test", Encoder: "encoder.onnx", Input: "in", Output: "out",
		Size: 32, Interpolation: Bilinear, Crop: Center, PromptsSHA256: PromptsSHA256(), Dimension: 3, Std: [3]float32{1, 1, 1}, LogitScale: 20,
		Embeddings: map[Activity][]float32{
			Gaming: {1, 0, 0}, Terminal: {0, 1, 0}, WebBrowsing: {0, 0, 1},
			SoftwareDevelopment: away, OfficeProductivity: away, VideoPlayback: away, Messaging: away, Desktop: away,
		},
	}
}

func writeModel(t testing.TB, dir string, m *Model, encoder []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, m.Encoder), encoder, 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := FileSHA256(filepath.Join(dir, m.Encoder))
	if err != nil {
		t.Fatal(err)
	}
	m.SHA256 = sum
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestName), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func canvas(w, h int) *image.YCbCr {
	return image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
}

// plain is a picture of one colour.
func plain(c color.RGBA, id uint64) Frame {
	m := canvas(64, 48)
	y, cb, cr := color.RGBToYCbCr(c.R, c.G, c.B)
	for i := range m.Y {
		m.Y[i] = y
	}
	for i := range m.Cb {
		m.Cb[i], m.Cr[i] = cb, cr
	}
	return Frame{Image: m, Rect: m.Rect, ID: id}
}

// text is a picture with a lot of detail, different for each id.
func text(w, h int, id uint64) Frame {
	m := canvas(w, h)
	s := id*2654435761 + 1
	for y := range h {
		for x := range w {
			if s = s*6364136223846793005 + 1442695040888963407; x%8 < 5 && y%16 < 11 && (s>>40+uint64(y/16)*id)%3 == 0 { //nolint:gosec // noise
				m.Y[y*m.YStride+x] = 220
			} else {
				m.Y[y*m.YStride+x] = byte(20 * id)
			}
		}
	}
	for i := range m.Cb {
		m.Cb[i], m.Cr[i] = 128, 128
	}
	return Frame{Image: m, Rect: m.Rect, ID: id}
}

func TestPromptsCoverTheActivities(t *testing.T) {
	if len(Prompts) != len(Activities) {
		t.Errorf("%d activities with prompts, want %d", len(Prompts), len(Activities))
	}
	for _, a := range Activities {
		if len(Prompts[a]) < 2 {
			t.Errorf("%s has %d prompts", a, len(Prompts[a]))
		}
	}
}

func TestDecide(t *testing.T) {
	m := testModel()
	nan := float32(math.NaN())
	for name, c := range map[string]struct {
		in   []float32
		l    Limits
		want Activity
	}{
		"clear":              {[]float32{5, 0, 0}, Limits{0.9, 0.5}, Gaming},
		"length is ignored":  {[]float32{0, 1e-3, 0}, Limits{0.9, 0.5}, Terminal},
		"below the margin":   {[]float32{1, 0.96, 0}, Limits{0.1, 0.5}, Unknown},
		"above the margin":   {[]float32{1, 0.96, 0}, Limits{0.1, 0.1}, Gaming},
		"below the minimum":  {[]float32{1, 0.96, 0}, Limits{0.7, 0}, Unknown},
		"tie":                {[]float32{1, 1, 0}, Limits{}, Unknown},
		"all alike":          {[]float32{1, 1, 1}, Limits{}, Unknown},
		"zero":               {[]float32{0, 0, 0}, Limits{}, Unknown},
		"not a number":       {[]float32{nan, 1, 0}, Limits{}, Unknown},
		"infinite":           {[]float32{float32(math.Inf(1)), 1, 0}, Limits{}, Unknown},
		"another dimension":  {[]float32{1, 0}, Limits{}, Unknown},
		"limits never given": {[]float32{1, 0, 0}, Limits{math.NaN(), 0}, Unknown},
	} {
		if r := m.decide(c.in, c.l); r.Activity != c.want || math.IsNaN(r.Score) || r.Score < 0 || r.Score > 1 {
			t.Errorf("%s: %+v, want %s", name, r, c.want)
		}
	}
	// By hand: exp(20*0.1/sqrt(1.01)) between the two, the rest about 0.
	r := m.decide([]float32{1, 0.9, 0}, Limits{})
	d := 20 * 0.1 / math.Sqrt(1+0.81)
	if p := 1 / (1 + math.Exp(-d)); math.Abs(r.Score-p) > 1e-4 || math.Abs(r.Margin-(2*p-1)) > 1e-4 {
		t.Errorf("score %v, margin %v; want %v, %v", r.Score, r.Margin, p, 2*p-1)
	}
}

func TestLoadModel(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadModel(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty directory: %v", err)
	}
	writeModel(t, dir, testModel(), []byte("weights"))
	m, err := LoadModel(dir)
	if err != nil || m.dim() != 3 {
		t.Fatal(m, err)
	}
	for name, change := range map[string]func(*Model){
		"path":          func(m *Model) { m.Encoder = "../encoder.onnx" },
		"no path":       func(m *Model) { m.Encoder = "" },
		"size":          func(m *Model) { m.Size = 0 },
		"interpolation": func(m *Model) { m.Interpolation = "nearest" },
		"std":           func(m *Model) { m.Std[1] = 0 },
		"scale":         func(m *Model) { m.LogitScale = 0 },
		"missing":       func(m *Model) { delete(m.Embeddings, Desktop) },
		"other":         func(m *Model) { delete(m.Embeddings, Desktop); m.Embeddings["cooking"] = []float32{1, 0, 0} },
		"short":         func(m *Model) { m.Embeddings[Desktop] = []float32{1} },
		"not unit":      func(m *Model) { m.Embeddings[Desktop] = []float32{2, 0, 0} },
		"crop":          func(m *Model) { m.Crop = "" },
		"mean":          func(m *Model) { m.Mean[2] = float32(math.NaN()) },
		"dimension":     func(m *Model) { m.Dimension = 4 },
		"threshold":     func(m *Model) { two := 2.0; m.Threshold = &two },
		"stale":         func(m *Model) { m.PromptsSHA256 = "" },
	} {
		m := testModel()
		change(m)
		if err := m.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "encoder.onnx"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadModel(dir); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("changed encoder: %v", err)
	}
}

// The descriptions of version 0.8.0. Another checksum makes every model that is
// installed useless until its administrator prepares it again, so it must not
// change by accident, for example with the remote model's prompt.
func TestInstalledModelsStayValid(t *testing.T) {
	const since080 = "4a282baba5a94095bcc99601c95d1b34009e4becf3e291b55f30c89464df93b6"
	if got := PromptsSHA256(); got != since080 {
		t.Errorf("Prompts or Activities changed (%s): every model has to be fetched or imported again. If that is meant, say so in the upgrade notes and change this test", got)
	}
}

// A model that was prepared with other descriptions is told from one that is
// broken, because fetching it again helps.
func TestStaleModel(t *testing.T) {
	old := PromptsSHA256()
	dir := t.TempDir()
	m := testModel()
	m.Source = Imported
	writeModel(t, dir, m, []byte("weights"))
	before := Prompts[Terminal]
	defer func() { Prompts[Terminal] = before }()
	Prompts[Terminal] = append([]string{"a teletype"}, before...)
	if PromptsSHA256() == old {
		t.Fatal("the checksum does not depend on the descriptions")
	}
	_, err := LoadModel(dir)
	if stale, ok := errors.AsType[*StaleError](err); !ok || stale.Source != Imported {
		t.Errorf("%v", err)
	}
}

func TestModelLimits(t *testing.T) {
	a, b := 0.9, 0.0
	m := testModel()
	if l := m.limits(Overrides{}); l != DefaultLimits {
		t.Errorf("without any: %v", l)
	}
	m.Threshold = &a
	if l := m.limits(Overrides{}); l != (Limits{a, DefaultLimits.Margin}) {
		t.Errorf("the model's: %v", l)
	}
	if l := m.limits(Overrides{&b, &b}); l != (Limits{}) {
		t.Errorf("overridden: %v", l)
	}
}

func TestPictures(t *testing.T) {
	m := image.NewNRGBA(image.Rect(3, 3, 104, 54)) // odd sides, and transparent
	f, err := FrameOf(m)
	if err != nil || f.Rect != image.Rect(0, 0, 100, 50) || f.Image.YCbCrAt(50, 25).Y < 250 {
		t.Errorf("%v, %v", f.Rect, err)
	}
	if err := newPreprocessor(testModel()).run(f); err != nil {
		t.Error(err)
	}
	if _, err := FrameOf(image.NewGray(image.Rect(0, 0, 1, 9))); err == nil {
		t.Error("a line is a picture")
	}
	if _, err := DecodePicture([]byte("GIF89a")); err == nil {
		t.Error("decoded nonsense")
	}
	huge := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x01\x00\x00\x00\x01\x00\x00\x08\x00\x00\x00\x00")
	huge = binary.BigEndian.AppendUint32(huge, crc32.ChecksumIEEE(huge[12:]))
	if _, err := DecodePicture(huge); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("huge: %v", err)
	}
}

func TestSquash(t *testing.T) {
	m := testModel()
	m.Crop = Squash
	p := newPreprocessor(m)
	c := canvas(200, 100)
	for y := range 100 {
		for x := range 200 {
			if x >= 20 { // what a crop would cut off is black
				c.Y[c.YOffset(x, y)] = 255
			}
		}
	}
	for i := range c.Cb {
		c.Cb[i], c.Cr[i] = 128, 128
	}
	if err := p.run(Frame{Image: c, Rect: c.Rect}); err != nil {
		t.Fatal(err)
	}
	if l, r := p.rgb[3*(16*32)], p.rgb[3*(16*32+31)]; l > 5 || r < 250 {
		t.Errorf("left %d, right %d", l, r)
	}
}

func TestAverage(t *testing.T) {
	// The directions count, not the lengths.
	got, err := Average([][]float32{{10, 0}, {0, 1}})
	if s := float32(math.Sqrt(0.5)); err != nil || math.Abs(float64(got[0]-s)) > 1e-6 || math.Abs(float64(got[1]-s)) > 1e-6 {
		t.Error(got, err)
	}
	for _, bad := range [][][]float32{nil, {{1, 0}, {1}}, {{0, 0}}, {{1, 0}, {-1, 0}}} {
		if v, err := Average(bad); err == nil {
			t.Errorf("%v averages to %v", bad, v)
		}
	}
}

func spansOf(m *Model, offset, length float64, n int) []span {
	return newPreprocessor(m).spans(offset, length, n)
}

func TestSpans(t *testing.T) {
	m := testModel()
	// Halving with the widened triangle: 1/8, 3/8, 3/8, 1/8.
	s := spansOf(m, 0, 64, 64)
	if want := (span{9, []float32{0.125, 0.375, 0.375, 0.125}}); !reflect.DeepEqual(s[5], want) {
		t.Errorf("halving: %v, want %v", s[5], want)
	}
	// At the edge what is outside is left out: 3/7, 3/7, 1/7.
	if w := s[0].weights; s[0].first != 0 || len(w) != 3 || math.Abs(float64(w[0])-3.0/7) > 1e-6 || math.Abs(float64(w[2])-1.0/7) > 1e-6 {
		t.Errorf("edge: %v", s[0])
	}
	// The same size changes nothing, with either filter.
	for _, kind := range []string{Bilinear, Bicubic} {
		m.Interpolation = kind
		for i, s := range spansOf(m, 0, 32, 32) {
			for j, w := range s.weights {
				if want := map[bool]float32{true: 1}[s.first+j == i]; math.Abs(float64(w-want)) > 1e-6 {
					t.Errorf("%s: %d takes %v of %d", kind, i, w, s.first+j)
				}
			}
		}
	}
}

func TestPreprocess(t *testing.T) {
	// A wide canvas with a border, and in it a screen whose middle square is
	// red on the left and blue on the right, with white outside the square.
	m := canvas(200, 100)
	set := func(r image.Rectangle, c color.RGBA) {
		y, cb, cr := color.RGBToYCbCr(c.R, c.G, c.B)
		for py := r.Min.Y; py < r.Max.Y; py++ {
			for px := r.Min.X; px < r.Max.X; px++ {
				m.Y[m.YOffset(px, py)] = y
				m.Cb[m.COffset(px, py)], m.Cr[m.COffset(px, py)] = cb, cr
			}
		}
	}
	screen := image.Rect(20, 18, 180, 82) // 160x64: the square is x 68-132
	set(m.Rect, color.RGBA{0, 255, 0, 255})
	set(screen, color.RGBA{255, 255, 255, 255})
	set(image.Rect(68, 18, 100, 82), color.RGBA{255, 0, 0, 255})
	set(image.Rect(100, 18, 132, 82), color.RGBA{0, 0, 255, 255})
	model := testModel()
	model.Mean, model.Std = [3]float32{0.5, 0.25, 0}, [3]float32{0.5, 0.25, 2}
	p := newPreprocessor(model)
	if err := p.run(Frame{Image: m, Rect: screen}); err != nil {
		t.Fatal(err)
	}
	at := func(x, y int) [3]byte { i := 3 * (y*32 + x); return [3]byte(p.rgb[i : i+3]) }
	for _, c := range []struct {
		x, y int
		want [3]byte
	}{{3, 0, [3]byte{255, 0, 0}}, {3, 31, [3]byte{255, 0, 0}}, {28, 16, [3]byte{0, 0, 255}}} {
		for i, v := range at(c.x, c.y) {
			if d := int(v) - int(c.want[i]); d < -2 || d > 2 {
				t.Errorf("at %d,%d: %v, want %v", c.x, c.y, at(c.x, c.y), c.want)
				break
			}
		}
	}
	// Red channel first, (v/255-mean)/std, channel by channel.
	tensor := make([]float32, 3*32*32)
	p.fill(tensor)
	i := 16*32 + 3
	for c, want := range []float64{1, -1, 0} {
		if got := float64(tensor[c*32*32+i]); math.Abs(got-want) > 0.05 {
			t.Errorf("channel %d: %v, want %v", c, got, want)
		}
	}
	for name, f := range map[string]Frame{
		"none":    {},
		"outside": {Image: m, Rect: image.Rect(0, 0, 300, 100)},
		"odd":     {Image: m, Rect: image.Rect(1, 0, 100, 100)},
		"4:4:4":   {Image: image.NewYCbCr(image.Rect(0, 0, 64, 64), image.YCbCrSubsampleRatio444), Rect: image.Rect(0, 0, 64, 64)},
	} {
		if err := p.run(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Any shape of screen works, also one smaller than the model's input.
	for _, r := range []image.Rectangle{image.Rect(0, 0, 2, 2), image.Rect(0, 0, 200, 2), image.Rect(0, 0, 4, 100), image.Rect(2, 2, 24, 20)} {
		if err := p.run(Frame{Image: m, Rect: r}); err != nil {
			t.Errorf("%v: %v", r, err)
		}
	}
}

func TestPreprocessDoesNotAllocate(t *testing.T) {
	p, f := newPreprocessor(testModel()), text(640, 360, 1)
	if n := testing.AllocsPerRun(5, func() { _ = p.run(f) }); n != 0 {
		t.Errorf("%v allocations for each picture", n)
	}
}

func BenchmarkPreprocess(b *testing.B) {
	for _, c := range []struct {
		name string
		w, h int
	}{{"1080p", 1920, 1080}, {"2160p", 3840, 2160}} {
		b.Run(c.name, func(b *testing.B) {
			m := testModel()
			m.Size = 256
			p, f := newPreprocessor(m), text(c.w, c.h, 1)
			for b.Loop() {
				_ = p.run(f)
			}
		})
	}
}

// fakeEncoder answers with the average colour.
type fakeEncoder struct {
	in   []float32
	runs int
	err  error
}

func (e *fakeEncoder) input() []float32 { return e.in }
func (e *fakeEncoder) close() error     { return nil }
func (e *fakeEncoder) run() ([]float32, error) {
	e.runs++
	out, n := make([]float32, 3), len(e.in)/3
	for i, v := range e.in {
		out[i/n] += v / float32(n)
	}
	return out, e.err
}

func TestClassifierReusesAnUnchangedScreen(t *testing.T) {
	e := &fakeEncoder{in: make([]float32, 3*32*32)}
	c := newClassifier(testModel(), Limits{0.5, 0.1}, e)
	step := func(rgb color.RGBA, want Activity, runs int) {
		t.Helper()
		r, err := c.Classify(t.Context(), plain(rgb, 0))
		if err != nil || r.Activity != want || e.runs != runs {
			t.Errorf("%v: %+v, %v after %d runs; want %s after %d", rgb, r, err, e.runs, want, runs)
		}
	}
	step(color.RGBA{200, 0, 0, 255}, Gaming, 1)
	step(color.RGBA{200, 0, 0, 255}, Gaming, 1)
	if r, _ := c.Classify(t.Context(), plain(color.RGBA{200, 0, 0, 255}, 0)); r.Inference != 0 || r.Score == 0 || r.Provisional {
		t.Errorf("repeated: %+v", r)
	}
	// Something small on the screen.
	f := plain(color.RGBA{200, 0, 0, 255}, 0)
	f.Image.Y[24*64+32] += 40
	if _, err := c.Classify(t.Context(), f); err != nil || e.runs != 1 {
		t.Errorf("a changed pixel: %v, %d runs", err, e.runs)
	}
	step(color.RGBA{0, 200, 0, 255}, Terminal, 2)
	// After an error the same screen is tried again.
	e.err = errors.New("broken")
	if _, err := c.Classify(t.Context(), plain(color.RGBA{0, 0, 200, 255}, 0)); err == nil {
		t.Error("no error")
	}
	e.err = nil
	step(color.RGBA{0, 200, 0, 255}, Terminal, 4)
}

type fakeClassifier struct {
	classify func(Frame) (Result, error)
}

func (c fakeClassifier) Classify(_ context.Context, f Frame) (Result, error) { return c.classify(f) }
func (fakeClassifier) Close() error                                          { return nil }

type recorded struct {
	mu    sync.Mutex
	seen  map[string]int
	total float64 // of the shares
	kept  []Source
}

func (m *recorded) add(s string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = map[string]int{}
	}
	m.seen[s]++
}
func (m *recorded) Classified(a Activity, s Source, share float64) {
	if share == 1 {
		m.add(string(a))
	} else {
		m.add(fmt.Sprintf("%v %s %s", share, s, a))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.total += share
}
func (m *recorded) keep(_ Frame, s Source) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kept = append(m.kept, s)
}
func (m *recorded) Inferred(_ Source, d time.Duration) { m.add("inferred " + d.String()) }
func (m *recorded) Skipped(s Skip)                     { m.add("skipped " + string(s)) }
func (m *recorded) expect(t *testing.T, when string, want map[string]int) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !reflect.DeepEqual(m.seen, want) {
		t.Errorf("%s: %v, want %v", when, m.seen, want)
	}
	m.seen = nil
}

func TestSampler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu     sync.Mutex // the sampler reads what the test changes
			latest *Frame
			calls  int
			fail   error
			took   = 50 * time.Millisecond
			none   bool
			logged strings.Builder
			m      recorded
			kept   []uint64
		)
		s := Sampler{
			Keep: func(f Frame, _ Source) { kept = append(kept, f.ID) },
			Classifier: fakeClassifier{func(f Frame) (Result, error) {
				mu.Lock()
				calls++
				d, err, none := took, fail, none
				mu.Unlock()
				time.Sleep(d)
				if none {
					return Result{Activity: Unknown, Source: Remote, NoAnswer: true, Provisional: true}, nil
				}
				return Result{Activity: Gaming, Inference: d}, err
			}},
			Latest:  func() *Frame { mu.Lock(); defer mu.Unlock(); return latest },
			Metrics: &m,
			Log:     slog.New(slog.NewTextHandler(&logged, nil)),
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { defer close(stopped); s.Run(ctx, 5*time.Second) }()
		set := func(f *Frame, d time.Duration, err error) {
			mu.Lock()
			defer mu.Unlock()
			latest, took, fail = f, d, err
		}
		// Changes happen between the samples, at 5, 10, 15... seconds.
		time.Sleep(time.Second)
		wait := func(n int) { time.Sleep(time.Duration(n) * 5 * time.Second); synctest.Wait() }

		wait(2)
		m.expect(t, "nobody there", map[string]int{"skipped not_live": 2})

		set(&Frame{ID: 1}, took, nil)
		wait(3)
		m.expect(t, "a still screen", map[string]int{"gaming": 3, "inferred 50ms": 1, "skipped unchanged": 2})
		if calls != 1 {
			t.Errorf("classified %d times", calls)
		}

		set(&Frame{ID: 2}, 9*time.Second, nil)
		wait(3)
		m.expect(t, "slow", map[string]int{"gaming": 2, "inferred 9s": 1, "skipped busy": 1, "skipped unchanged": 1})

		set(&Frame{ID: 3}, time.Millisecond, errors.New("broken"))
		wait(2)
		m.expect(t, "failing", map[string]int{"skipped error": 2})
		if n := strings.Count(logged.String(), "broken"); n != 1 {
			t.Errorf("logged %d times: %s", n, logged.String())
		}
		set(&Frame{ID: 3}, time.Millisecond, nil)
		wait(1)
		m.expect(t, "recovered", map[string]int{"gaming": 1, "inferred 1ms": 1})

		// Without an answer, the same picture is tried again.
		mu.Lock()
		none = true
		mu.Unlock()
		set(&Frame{ID: 5}, 0, nil)
		wait(2)
		m.expect(t, "no answer", map[string]int{"unknown": 2, "skipped error": 2})
		mu.Lock()
		none = false
		mu.Unlock()
		set(&Frame{ID: 5}, time.Millisecond, nil)
		wait(1)
		m.expect(t, "an answer", map[string]int{"gaming": 1, "inferred 1ms": 1})

		// Stopping waits for the classification that is going on, so that
		// the classifier can be closed.
		set(&Frame{ID: 4}, 7*time.Second, nil)
		wait(1)
		start := time.Now()
		cancel()
		<-stopped
		if d := time.Since(start); d <= 0 || d > 7*time.Second {
			t.Errorf("stopped after %v", d)
		}
		// Each picture once, and only if a model has answered.
		if !slices.Equal(kept, []uint64{1, 2, 3, 5, 4}) {
			t.Errorf("kept %v", kept)
		}
	})
}
