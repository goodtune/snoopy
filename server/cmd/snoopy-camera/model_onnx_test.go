//go:build cgo && onnx

package main

import (
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"snoopy/internal/camera/activity/modeldir"
)

func TestActivityTest(t *testing.T) {
	library := os.Getenv("SNOOPY_TEST_ACTIVITY_LIBRARY")
	if library == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_LIBRARY is not set")
	}
	a := newAdmin(t)
	a.env["SNOOPY_CAMERA_ACTIVITY_LIBRARY"] = library
	if err := modeldir.Import(t.Context(), modeldir.Library(library), a.dir, a.pkg.Spec(a.files), t.Logf); err != nil {
		t.Fatal(err)
	}
	picture := filepath.Join(a.files, "screen.png")
	f, err := os.Create(picture) //nolint:gosec // in a test directory
	if err != nil {
		t.Fatal(err)
	}
	m := image.NewRGBA(image.Rect(0, 0, 65, 33))
	for i := range m.Pix {
		m.Pix[i] = uint8(100 + i%4*50) //nolint:gosec // small
	}
	if err := png.Encode(f, m); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	a.expect(a.run(0, "activity-test", picture), "small, threshold 0.7, margin 0.6", "screen.png: ", "gaming ", "video_playback ")
	a.expect(a.run(0, "activity-test", "--threshold", "1", "--margin", "1", picture), ": unknown")
	// The others are still classified.
	a.expect(a.run(1, "activity-test", "missing.png", picture), "missing.png", "screen.png: ")
}
