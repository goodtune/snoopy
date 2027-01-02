package exif

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestInsert lets other programs read what was written: ffprobe, and ExifTool
// if it is there, which also complains about what is not quite right.
func TestInsert(t *testing.T) {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2027, 3, 5, 17, 2, 11, 250e6, time.FixedZone("", 3600))
	out, err := Insert(b.Bytes(), Info{At: at, Description: "Screen of alex", Software: "snoopy-camera 1.2", Host: "tür", Comment: "user=alex"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(out)); err != nil {
		t.Errorf("not a picture any more: %v", err)
	}
	path := filepath.Join(t.TempDir(), "x.jpg")
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	read := false
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"ffprobe", "-v", "warning", "-show_frames", path}, []string{
			"TAG:DateTimeOriginal=2027:03:05 16:02:11", "TAG:0x9011=+00:00" /* OffsetTimeOriginal */, "TAG:SubSecTimeOriginal=250",
			"TAG:ImageDescription=Screen of alex", "TAG:Software=snoopy-camera 1.2", "TAG:0x013C=t?r", /* HostComputer */
		}},
		{[]string{"exiftool", "-s", "-G1", "-validate", "-warning", "-a", "-All", path}, []string{
			"SubSecDateTimeOriginal          : 2027:03:05 16:02:11.250+00:00", "UserComment                     : user=alex",
		}},
	} {
		if _, err := exec.LookPath(c.args[0]); err != nil {
			continue
		}
		read = true
		text, err := exec.CommandContext(t.Context(), c.args[0], c.args[1:]...).CombinedOutput() //nolint:gosec // test
		if err != nil {
			t.Errorf("%s: %v", c.args[0], err)
		}
		// What ExifTool misses is about the camera's optics and the like.
		for l := range strings.Lines(string(text)) {
			if strings.Contains(l, "Warning  ") && !strings.Contains(l, "Missing required") {
				t.Errorf("%s: %s", c.args[0], l)
			}
		}
		for _, w := range c.want {
			if !strings.Contains(string(text), w) {
				t.Errorf("%s does not say %q:\n%s", c.args[0], w, text)
			}
		}
	}
	if !read {
		t.Skip("neither ffprobe nor exiftool found")
	}
}

func TestInsertRefuses(t *testing.T) {
	if _, err := Insert([]byte("PNG!"), Info{}); err == nil {
		t.Error("no JPEG")
	}
	if _, err := Insert([]byte{0xFF, 0xD8, 0xFF, 0xD9}, Info{Comment: strings.Repeat("x", 1<<16)}); err == nil {
		t.Error("too long")
	}
}
