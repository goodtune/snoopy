package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// stillStartMP4 writes what GNOME records when the screen is still at first:
// frames 1.0015 s apart, the first after 1.19 s, from which ffmpeg guesses a
// frame rate of 5000/5959.
func stillStartMP4(t *testing.T, frames int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "still.mp4")
	args := []string{"-f", "lavfi", "-i", "testsrc=size=320x240:rate=1", "-frames:v", fmt.Sprint(frames),
		"-vf", "settb=1/10000,setpts='if(eq(N,0),0,11918+(N-1)*10015)'", "-fps_mode", "passthrough", "-enc_time_base", "1:10000"}
	args = append(args, mp4Codec(t)...)
	ff(t, append(args, "-g", "30", "-bf", "0", "-pix_fmt", "yuv420p", "-video_track_timescale", "10000", "-movflags", "frag_every_frame", path)...)
	return path
}

// withoutTimeBase are decoderArgs as they were before.
func withoutTimeBase() []string {
	args := decoderArgs(time.Second)
	i := slices.Index(args, "-enc_time_base")
	return slices.Delete(args, i, i+2)
}

// TestDecoderStillStart is the regression test for the decoder stopping for
// good at "Invalid pts (4) <= last (4)".
func TestDecoderStillStart(t *testing.T) {
	requireMedia(t)
	const frames = 40
	path := stillStartMP4(t, frames)
	plain, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := exec.Command("ffmpeg", withoutTimeBase()...)
	cmd.Stdin, cmd.Stderr = bytes.NewReader(plain), &stderr
	old, _ := cmd.Output()
	n := 0
	_ = readJPEGs(bytes.NewReader(old), maxFrameBytes, func([]byte) { n++ })
	t.Logf("without -enc_time_base: %d of %d frames: %s", n, frames, bytes.TrimSpace(stderr.Bytes()))
	if n == frames {
		t.Log("this ffmpeg does not have the fault; the rest only checks the arguments")
	}

	noFailure := func(format string, a ...any) {
		if s := fmt.Sprintf(format, a...); strings.Contains(s, "stop") {
			t.Error(s)
		}
	}
	dir := t.TempDir()
	for name, recording := range map[string][]byte{"ffmpeg.mp4": plain, "gnome.mp4": wholeFile(gnomeLayout(t, path))} {
		t.Run(name, func(t *testing.T) {
			rec := filepath.Join(dir, name)
			if err := os.WriteFile(rec, recording, 0o600); err != nil {
				t.Fatal(err)
			}
			f := follow(t, rec, noFailure)
			waitUntil(t, "every frame", func() bool { return f.frames() >= frames })
		})
	}

	// Written by GNOME's own encoder and muxer, where they are installed.
	gst, err := exec.LookPath("gst-launch-1.0")
	for _, el := range []string{"qtdemux", "openh264dec", "openh264enc", "h264parse", "mp4mux"} {
		if err != nil || mp4Codec(t)[1] != "libx264" || exec.Command("gst-inspect-1.0", el).Run() != nil {
			t.Logf("without GStreamer's %s", el)
			return
		}
	}
	rec := filepath.Join(dir, "gstreamer.mp4")
	mux := exec.Command(gst, "-q", "filesrc", "location="+path, "!", "qtdemux", "!", "h264parse", "!", "openh264dec", "!", //nolint:gosec // test
		"videoconvert", "!", "openh264enc", "complexity=low", "qp-max=26", "qp-min=26", "!", "h264parse", "!", "identity", "sleep-time=50000", "!",
		"mp4mux", "fragment-duration=500", "fragment-mode=first-moov-then-finalise", "!", "filesink", "buffer-mode=unbuffered", "location="+rec)
	if err := mux.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Process.Kill(); _ = mux.Wait() }()
	waitUntil(t, "GStreamer's file", func() bool { fi, err := os.Stat(rec); return err == nil && fi.Size() > 0 })
	f := follow(t, rec, noFailure)
	// The last fragment may only be described by the index of the finished file.
	waitUntil(t, "GStreamer's frames", func() bool { return f.frames() >= frames-2 })
}

// TestFollowerSkipsWhatDoesNotDecode brings the same fault back, as an example
// of a recording that stops every decoder at the same frame.
func TestFollowerSkipsWhatDoesNotDecode(t *testing.T) {
	requireMedia(t)
	const frames = 40 // keyframes: the first and the 31st
	path := stillStartMP4(t, frames)
	plain, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, frags := gnomeLayout(t, path)
	all := selectedFrames(t, path)
	want := all[len(all)-1]
	dir := t.TempDir()
	old := filepath.Join(dir, "ffmpeg")
	const script = `#!/bin/sh
for a; do
	shift
	case "$a" in -enc_time_base | 1:1000) ;; *) set -- "$@" "$a" ;; esac
done
exec ffmpeg "$@"
`
	if err := os.WriteFile(old, []byte(script), 0o700); err != nil { //nolint:gosec // it is run
		t.Fatal(err)
	}
	cmd := exec.Command(old, decoderArgs(time.Second)...) //nolint:gosec // test
	cmd.Stdin = bytes.NewReader(plain)
	if out, err := cmd.CombinedOutput(); err == nil && !bytes.Contains(out, []byte("Invalid pts")) {
		t.Skip("this ffmpeg does not have the fault")
	}

	for name, recording := range map[string][]byte{"index first": plain, "gnome": wholeFile(head, frags)} {
		t.Run(name, func(t *testing.T) {
			rec := filepath.Join(t.TempDir(), "rec.mp4")
			// Up to frame 20 there is nothing to skip to.
			part := recording[:len(recording)/2]
			if err := os.WriteFile(rec, part, 0o600); err != nil {
				t.Fatal(err)
			}
			logs := &syncBuffer{}
			f := newFollower(rec, func(format string, a ...any) { _, _ = fmt.Fprintf(logs, format+"\n", a...) })
			f.ffmpeg, f.backoff = old, 10*time.Millisecond
			runFollower(t, f)
			w, err := os.OpenFile(rec, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			// Newer ffmpeg versions notice the failure of the encoder only
			// when more of the recording arrives.
			warned := false
			rest := recording[len(part):]
			for i := range 50 {
				if _, err := w.Write(rest[i*len(rest)/50 : (i+1)*len(rest)/50]); err != nil {
					t.Fatal(err)
				}
				time.Sleep(30 * time.Millisecond)
				if !warned && logs.count("WARNING") == 1 {
					warned = true
					if n := f.frames(); n > 6 {
						t.Errorf("%d frames after %d decoders: the start was shown again", n, maxSameFailure)
					}
				}
			}
			waitUntil(t, "the newest frame", func() bool { b, _ := f.Latest(); return bytes.Equal(b, want) })
			if n := logs.count("WARNING"); n != 1 {
				t.Errorf("%d warnings, want 1", n)
			}
			if n := logs.count("restarting in"); n != maxSameFailure-1 {
				t.Errorf("%d restart lines, want %d", n, maxSameFailure-1)
			}
		})
	}
}

func TestMP4StartsWithKeyframe(t *testing.T) {
	moof := func(tfhd, trun []byte) []byte {
		return mp4Box("moof", mp4Box("mfhd", make([]byte, 8)), mp4Box("traf", mp4Box("tfhd", tfhd), mp4Box("trun", trun)))
	}
	const sync, delta = 0x00000040, 0x000100c0
	join := func(v ...int) []byte {
		var b []byte
		for _, n := range v {
			b = append(b, be32(n)...)
		}
		return b
	}
	for name, tt := range map[string]struct {
		box  []byte
		want bool
	}{
		"gstreamer, key":   {moof(join(1, 1, 0, 99), join(0x701, 1, 16, 100, 900, sync)), true},
		"gstreamer, delta": {moof(join(1, 1, 0, 99), join(0x701, 1, 16, 100, 900, delta)), false},
		"first sample":     {moof(join(0x20, 1, delta), join(0x205, 2, 16, sync, 900, 901)), true},
		"default, key":     {moof(join(0x38, 1, 100, 900, sync), join(1, 1, 16)), true},
		"default, delta":   {moof(join(0x38, 1, 100, 900, delta), join(1, 1, 16)), false},
		"unknown":          {moof(join(0, 1), join(1, 1, 16)), false},
		"no run":           {mp4Box("moof", mp4Box("mfhd", make([]byte, 8))), false},
	} {
		if got := mp4StartsWithKeyframe(tt.box); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
		for i := range tt.box { // never a panic
			_ = mp4StartsWithKeyframe(tt.box[:i])
			bad := bytes.Clone(tt.box)
			bad[i] ^= 0xFF
			_ = mp4StartsWithKeyframe(bad)
			_ = dropMP4Samples(bad)
		}
	}
}
