package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"snoopy/internal/telemetry"
)

// oldPictures fills dir as an earlier version did, with n pictures and the
// placeholder, of 1000 bytes each.
func oldPictures(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	names := []string{"waiting.jpg"}
	for range n {
		names = append(names, uuid.New().String()+".jpg")
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 1000), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func count(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func gone(path string) bool { _, err := os.Lstat(path); return os.IsNotExist(err) }

func TestRemoveOldPictures(t *testing.T) {
	type env struct{ home, dir, video string }
	for name, tt := range map[string]struct {
		setup func(t *testing.T, e env)
		keep  func(e env) string
		check func(t *testing.T, e env)
		log   string // what the only line contains, "" for no line
	}{
		"pictures": {
			setup: func(t *testing.T, e env) { oldPictures(t, e.dir, 1499) },
			check: func(t *testing.T, e env) {
				if !gone(e.dir) {
					t.Error("the directory is still there")
				}
			},
			log: "Removed 1500 old live-view pictures (1.5 MB) from ",
		},
		"other files": {
			setup: func(t *testing.T, e env) {
				oldPictures(t, e.dir, 2)
				id := uuid.New().String()
				for _, f := range []string{"holiday.jpg", "notes.txt", id, id + ".jpg.bak", "{" + id + "}.jpg"} {
					if err := os.WriteFile(filepath.Join(e.dir, f), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Mkdir(filepath.Join(e.dir, uuid.New().String()+".jpg"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(e.video, "a.webm"), filepath.Join(e.dir, uuid.New().String()+".jpg")); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, e env) {
				if n := count(t, e.dir); n != 7 {
					t.Errorf("%d other files left, want 7", n)
				}
			},
			log: "Removed 3 old",
		},
		"symlinked directory": {
			setup: func(t *testing.T, e env) {
				oldPictures(t, filepath.Join(e.home, "elsewhere"), 2)
				if err := os.Symlink(filepath.Join(e.home, "elsewhere"), e.dir); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, e env) {
				if n := count(t, filepath.Join(e.home, "elsewhere")); n != 3 || gone(e.dir) {
					t.Errorf("%d pictures left behind the link, want 3; link gone: %v", n, gone(e.dir))
				}
			},
			log: "not a directory",
		},
		"another user's": {
			setup: func(t *testing.T, e env) {
				if os.Getuid() != 0 {
					t.Skip("needs root")
				}
				oldPictures(t, e.dir, 2)
				if err := os.Chown(e.dir, 12345, 12345); err != nil {
					t.Skip(err)
				}
			},
			check: func(t *testing.T, e env) {
				if n := count(t, e.dir); n != 3 {
					t.Errorf("%d pictures left, want 3", n)
				}
			},
			log: "belongs to another user",
		},
		"cannot delete": {
			setup: func(t *testing.T, e env) {
				if os.Getuid() == 0 {
					t.Skip("root can")
				}
				oldPictures(t, e.dir, 2)
				if err := os.Chmod(e.dir, 0o500); err != nil { //nolint:gosec // test
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(e.dir, 0o700) }) //nolint:gosec // test
			},
			check: func(*testing.T, env) {},
			log:   "not removed: ",
		},
		"recordings in the same directory": {
			setup: func(t *testing.T, e env) { oldPictures(t, e.dir, 2) },
			keep:  func(e env) string { return e.dir },
			check: func(t *testing.T, e env) {
				if n := count(t, e.dir); n != 0 {
					t.Errorf("%d files left", n)
				}
			},
			log: "Removed 3 old",
		},
		"nothing there": {
			setup: func(*testing.T, env) {},
			check: func(*testing.T, env) {},
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			e := env{home, oldPicturesDir(home), filepath.Join(home, ".cache", "snoopy", "video")}
			if err := os.MkdirAll(e.video, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(e.video, "a.webm"), []byte("video"), 0o600); err != nil {
				t.Fatal(err)
			}
			tt.setup(t, e)
			keep := e.video
			if tt.keep != nil {
				keep = tt.keep(e)
			}
			var lines []string
			run := func() {
				lines = nil
				removeOldPictures(t.Context(), e.dir, keep, telemetry.Logf(func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }))
			}
			run()
			if tt.log == "" && len(lines) > 0 || tt.log != "" && (len(lines) != 1 || !strings.Contains(lines[0], tt.log)) {
				t.Errorf("log = %q, want one line with %q", lines, tt.log)
			}
			tt.check(t, e)
			if b, err := os.ReadFile(filepath.Join(e.video, "a.webm")); err != nil || string(b) != "video" {
				t.Errorf("recording: %q, %v", b, err)
			}
			if run(); strings.HasPrefix(tt.log, "Removed") && len(lines) > 0 {
				t.Errorf("second start: log = %q", lines)
			}
		})
	}
}

// The recorder does it at every start, whoever configured it.
func TestRecorderRemovesOldPictures(t *testing.T) {
	settings := map[string]string{"SNOOPY_CAMERA_SOCKET": "none"}
	managed := map[string]string{"SNOOPY_MANAGED": "1", "SNOOPY_CAMERA_SOCKET": "none"}
	for name, tt := range map[string]struct {
		file managedFile
		env  map[string]string
	}{
		"managed":   {managedFile{path: "/etc/snoopy/snoopy.conf", values: managed, mode: 0o644}, nil},
		"unmanaged": {managedFile{}, settings},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir := oldPicturesDir(home)
			oldPictures(t, dir, 2)
			res, err := resolveConfig(tt.file, lookupMap(tt.env), nil, &bytes.Buffer{})
			if err != nil || res.managed != (name == "managed") {
				t.Fatalf("managed = %v, %v", res.managed, err)
			}
			a, b, _ := newFakePair()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- record(ctx, res.opts, stdLog(), nil, a, b) }()
			waitFor(t, 5*time.Second, "recording", func() bool { return recordingCount(a) == 1 })
			waitFor(t, 5*time.Second, "the pictures to go", func() bool { return gone(dir) })
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
			if n := logs.count("Removed 3 old live-view pictures"); n != 1 {
				t.Errorf("logged %d times", n)
			}
			if gone(filepath.Join(home, ".cache", "snoopy", "video")) {
				t.Error("the recordings' directory is gone")
			}
		})
	}
}
