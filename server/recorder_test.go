package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"snoopy/internal/camera/frames"
)

// listeners describes the sockets this process would receive connections or
// datagrams on.
func listeners(t *testing.T) []string {
	t.Helper()
	mine := map[string]bool{}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip(err)
	}
	for _, fd := range fds {
		if l, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && strings.HasPrefix(l, "socket:[") {
			mine[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")] = true
		}
	}
	var found []string
	for _, proto := range []string{"tcp", "tcp6", "udp", "udp6", "unix"} {
		table, err := os.ReadFile("/proc/self/net/" + proto)
		if err != nil {
			continue // no IPv6
		}
		for _, line := range strings.Split(string(table), "\n")[1:] {
			f := strings.Fields(line)
			switch {
			case proto == "unix":
				const acceptsConnections = "00010000"
				if len(f) >= 7 && f[3] == acceptsConnections && mine[f[6]] {
					found = append(found, strings.Join(append([]string{proto}, f[7:]...), " "))
				}
			case len(f) >= 10 && mine[f[9]] && (f[3] == "0A" || strings.HasPrefix(proto, "udp")):
				found = append(found, proto+" "+f[1])
			}
		}
	}
	return found
}

func TestListenersSeesThem(t *testing.T) {
	before := len(listeners(t))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if got := listeners(t); len(got) != before+1 {
		t.Errorf("listeners = %v after opening one more than %d", got, before)
	}
}

// Everyone logged in to a computer has a recorder of their own. Until 0.7.0
// the second could not open the web page's port and was restarted for ever.
// Here two run side by side, with the configuration that did that.
func TestTwoRecordersShareNothing(t *testing.T) {
	requireMedia(t)
	logs := captureLog(t)
	source := filepath.Join(t.TempDir(), "source.webm")
	gnomeLikeWebM(t, source, 3)
	video, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}

	// snoopy-camera, the one socket on the machine.
	socket := filepath.Join(t.TempDir(), "frames.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pictures := map[net.Conn]int{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				for {
					if _, err := frames.Read(c); err != nil {
						return
					}
					mu.Lock()
					pictures[c]++
					mu.Unlock()
				}
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	before := listeners(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type recorderUnderTest struct {
		a, b *fakeScreencaster
		dir  string
		done chan error
	}
	var both []recorderUnderTest
	for i := range 2 {
		home := t.TempDir()
		t.Setenv("HOME", home)
		env := map[string]string{"SNOOPY_CAMERA_SOCKET": socket}
		for k, v := range before070 {
			env[k] = v
		}
		env["SNOOPY_PORT"], env["SNOOPY_RTSP_MAX_HEIGHT"] = "8900", "1080"
		res, err := resolveConfig(managedFile{}, lookupMap(env), nil, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		r := recorderUnderTest{dir: filepath.Join(home, ".cache", "snoopy", "video"), done: make(chan error, 1)}
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(r.dir, "screen.webm")
		if err := os.WriteFile(file, video, 0o600); err != nil {
			t.Fatal(err)
		}
		r.a, r.b, _ = newFakePair()
		r.a.file = file
		go func() { r.done <- record(ctx, res.opts, stdLog(), newFakeEvents(false), r.a, r.b) }()
		// It has read HOME once it records.
		waitFor(t, 5*time.Second, fmt.Sprintf("recorder %d", i), func() bool { return totalStarts(r.a) == 1 })
		both = append(both, r)
	}
	waitUntil(t, "pictures from both", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(pictures) == 2
	})
	if got := listeners(t); !slices.Equal(got, before) {
		t.Errorf("listening on %v, want only what was there before, %v", got, before)
	}
	for i, r := range both {
		if recordingCount(r.a, r.b) != 1 {
			t.Errorf("recorder %d is not recording", i)
		}
		// Nothing but the recordings is written.
		entries, err := os.ReadDir(filepath.Dir(r.dir))
		if err != nil || len(entries) != 1 {
			t.Errorf("recorder %d wrote %v, %v", i, entries, err)
		}
		if n := logs.count("out=" + r.dir); n != 1 {
			t.Errorf("recorder %d: recording to %s logged %d times", i, r.dir, n)
		}
	}
	cancel()
	for i, r := range both {
		if err := <-r.done; err != nil {
			t.Errorf("recorder %d: %v", i, err)
		}
	}
}

// Without snoopy-camera to send it to, the picture is not decoded, and
// recording does not depend on the service or on ffmpeg.
func TestRecordsWithoutCamera(t *testing.T) {
	for name, tt := range map[string]struct {
		socket, ffmpeg string
		decoded        bool
		log            string
	}{
		"socket none":        {"", "#!/bin/sh\n: > \"$0.ran\"\n", false, "Recording only"},
		"no ffmpeg":          {"/nonexistent/frames.sock", "", false, "ffmpeg not found"},
		"camera not running": {"/nonexistent/frames.sock", "#!/bin/sh\n: > \"$0.ran\"\nexit 1\n", true, "No connection to snoopy-camera"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			bin := t.TempDir()
			ffmpeg := filepath.Join(bin, "ffmpeg")
			if tt.ffmpeg != "" {
				if err := os.WriteFile(ffmpeg, []byte(tt.ffmpeg), 0o700); err != nil { //nolint:gosec // has to run
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			t.Setenv("HOME", t.TempDir()) // old pictures are removed from there
			dir := t.TempDir()
			a, b, _ := newFakePair()
			a.file = filepath.Join(dir, "a.webm")
			if err := os.WriteFile(a.file, []byte("video"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- record(ctx, options{
					outDir: dir, segment: time.Hour, healthCheck: time.Hour, cameraSocket: tt.socket, keepRecordings: true,
				}, stdLog(), nil, a, b)
			}()
			ran := func() bool { _, err := os.Stat(ffmpeg + ".ran"); return err == nil }
			waitFor(t, 5*time.Second, "recording", func() bool { return recordingCount(a) == 1 })
			if tt.decoded {
				waitFor(t, 5*time.Second, "the decoder", ran)
			} else {
				time.Sleep(1200 * time.Millisecond) // more than one poll
				if ran() {
					t.Error("the recording is decoded for nobody")
				}
			}
			if n := logs.count(tt.log); n != 1 {
				t.Errorf("%q logged %d times, want once", tt.log, n)
			}
			if recordingCount(a) != 1 {
				t.Error("recording stopped")
			}
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}
