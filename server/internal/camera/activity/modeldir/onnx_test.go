//go:build cgo && onnx

package modeldir

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"path/filepath"
	"testing"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/activitytest"
)

func library(t *testing.T) Library {
	l := os.Getenv("SNOOPY_TEST_ACTIVITY_LIBRARY")
	if l == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_LIBRARY is not set")
	}
	return Library(l)
}

// ONNX Runtime computes the same embeddings as the tests' own engine, from
// an encoder of its own and from one that was cut out, and what comes out
// classifies pictures.
func TestImportWithONNXRuntime(t *testing.T) {
	l := library(t)
	if v, err := l.Version(); err != nil || v == "" {
		t.Fatal(v, err)
	}
	n := activitytest.Usual
	one := Spec{Name: "both", Source: activity.Imported, LogitScale: 100, Size: 32, Interpolation: activity.Bilinear, Mean: &[3]float32{}, Std: &[3]float32{1, 1, 1}}
	files := t.TempDir()
	one.Vision = write(t, files, "both.onnx", activitytest.Model(activitytest.Vision(n, 0), activitytest.Text(n, 0)))
	one.Text, one.Tokenizer = one.Vision, write(t, files, "tokenizer.json", activitytest.Tokenizer(false))
	for name, s := range map[string]Spec{"pair": pair(t), "one file": one} {
		real, fake := filepath.Join(t.TempDir(), "model"), filepath.Join(t.TempDir(), "model")
		if err := Import(t.Context(), l, real, s, t.Logf); err != nil {
			t.Fatal(name, err)
		}
		if err := Import(t.Context(), new(activitytest.Engine), fake, s, t.Logf); err != nil {
			t.Fatal(name, err)
		}
		a, errA := Check(real)
		b, errB := Check(fake)
		if errA != nil || errB != nil {
			t.Fatal(name, errA, errB)
		}
		for _, k := range activity.Activities {
			if c, err := cosine(a.Embeddings[k], b.Embeddings[k]); err != nil || c < 0.99999 {
				t.Errorf("%s: %s: %v, %v", name, k, c, err)
			}
		}
		zero := 0.0
		c, info, err := activity.Open(string(l), real, activity.Overrides{Threshold: &zero, Margin: &zero})
		if err != nil {
			t.Fatal(name, err)
		}
		// The colour that is nearest to an activity, by hand.
		m := image.NewRGBA(image.Rect(0, 0, 64, 32))
		draw.Draw(m, m.Rect, image.NewUniform(color.RGBA{230, 20, 20, 255}), image.Point{}, draw.Src)
		f, err := activity.FrameOf(m)
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.Classify(t.Context(), f)
		best, top := activity.Unknown, math.Inf(-1)
		for _, k := range activity.Activities {
			var dot float64
			for i, v := range []float64{230, 20, 20} {
				dot += (v/255 - float64(a.Mean[i])) / float64(a.Std[i]) * float64(a.Embeddings[k][i])
			}
			if dot > top {
				best, top = k, dot
			}
		}
		if err != nil || r.Activity != best || info.Model != a.Name {
			t.Errorf("%s: %+v, %v; want %s", name, r, err, best)
		}
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
}

// A file that is well formed but not a working model is noticed before it
// is installed.
func TestBrokenModelIsNotInstalled(t *testing.T) {
	l := library(t)
	s := pair(t)
	s.Vision = write(t, t.TempDir(), "see.onnx", activitytest.Model(
		activitytest.Node("NoSuchOperation", []string{"picture"}, []string{"picture_vector"}),
		activitytest.Input("picture", 1, 1, 3, 48, 48), activitytest.Output("picture_vector", 1, 1, 3)))
	root := t.TempDir()
	if err := Import(t.Context(), l, filepath.Join(root, "model"), s, t.Logf); err == nil {
		t.Error("installed")
	}
	if got := list(t, root); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// TestSupportedModel makes the model directory from the published files in
// SNOOPY_TEST_ACTIVITY_FILES (model.onnx and tokenizer.json), and compares it
// with one made in another way, if there is one (SNOOPY_TEST_ACTIVITY_MODEL).
func TestSupportedModel(t *testing.T) {
	l, files := library(t), os.Getenv("SNOOPY_TEST_ACTIVITY_FILES")
	if files == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_FILES is not set")
	}
	dir := filepath.Join(t.TempDir(), "model")
	if err := NewFetcher().Fetch(t.Context(), l, dir, files, "test", TinyCLIP(), t.Logf); err != nil {
		t.Fatal(err)
	}
	m, err := Check(dir)
	if err != nil {
		t.Fatal(err)
	}
	reference := os.Getenv("SNOOPY_TEST_ACTIVITY_MODEL")
	if reference == "" {
		return
	}
	r, err := activity.LoadModel(reference)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range activity.Activities {
		if c, err := cosine(m.Embeddings[k], r.Embeddings[k]); err != nil || c < 0.99999 {
			t.Errorf("%s: %v, %v", k, c, err)
		}
	}
}
