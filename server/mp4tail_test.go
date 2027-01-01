package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func be32(v int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(v)) }
func be64(v int) []byte { return binary.BigEndian.AppendUint64(nil, uint64(v)) }

func mp4Box(typ string, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	return append(append(be32(8+len(b)), typ...), b...)
}

func moovBox(stco ...int) []byte {
	b := append(be32(0), be32(len(stco))...)
	for _, o := range stco {
		b = append(b, be32(o)...)
	}
	return mp4Box("moov", mp4Box("mvhd", make([]byte, 20)),
		mp4Box("trak", mp4Box("mdia", mp4Box("minf", mp4Box("stbl", mp4Box("stco", b))))))
}

// moofBox has one run; base < 0 means relative to the moof.
func moofBox(base, offset int) []byte {
	tfhd := bytes.Join([][]byte{be32(0x020000), be32(1)}, nil)
	if base >= 0 {
		tfhd = bytes.Join([][]byte{be32(1), be32(1), be64(base)}, nil)
	}
	return mp4Box("moof", mp4Box("mfhd", make([]byte, 8)),
		mp4Box("traf", mp4Box("tfhd", tfhd), mp4Box("trun", be32(1), be32(1), be32(offset))))
}

// lockedBuffer is a bytes.Buffer for one writer and one reader.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *lockedBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *lockedBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// tailTo runs tailRecording over path until the test ends.
func tailTo(t *testing.T, path string) (*lockedBuffer, <-chan error) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	out := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() { defer close(stopped); done <- tailRecording(ctx, out, f, 5*time.Millisecond, nil) }()
	t.Cleanup(func() { cancel(); <-stopped; _ = f.Close() })
	return out, done
}

// TestTailMP4ReordersGStreamerFragments writes a recording step by step the
// way GStreamer does and checks what comes out after each step.
func TestTailMP4ReordersGStreamerFragments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rec.webm") // the name does not matter
	w, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	pos := 0
	put := func(b []byte) {
		t.Helper()
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		pos += len(b)
	}
	free := mp4Box("free")
	ftyp := mp4Box("ftyp", []byte("isom0000"))
	out, _ := tailTo(t, path)
	want := ""
	expect := func(step string) {
		t.Helper()
		waitUntil(t, step, func() bool { return len(out.String()) >= len(want) })
		time.Sleep(30 * time.Millisecond) // anything too much would show up
		if got := out.String(); got != want {
			t.Fatalf("%s:\n got %q\nwant %q", step, got, want)
		}
	}
	// fragment writes free, mdat (size 0 first) and the index.
	fragment := func(data string, index func(freeAt int) []byte, moved func(freeAt int) []byte) {
		t.Helper()
		start := pos
		put(free)
		want += string(free)
		put(append(be32(0), "mdat"...))
		put([]byte(data[:3]))
		expect("unfinished mdat")
		put([]byte(data[3:]))
		if _, err := w.WriteAt(be32(8+len(data)), int64(start+8)); err != nil {
			t.Fatal(err)
		}
		expect("finished mdat without index")
		idx := index(start)
		put(idx[:10])
		expect("unfinished index")
		put(idx[10:])
		want += string(moved(start)) + string(mp4Box("mdat", []byte(data)))
		expect("complete fragment")
	}

	put(ftyp)
	want += string(ftyp)
	fragment("first data", func(at int) []byte { return moovBox(at+16, at+20) },
		func(at int) []byte { n := len(moovBox(0, 0)); return moovBox(at+16+n, at+20+n) })
	for _, data := range []string{"second", "the third one"} {
		n := len(moofBox(0, 0))
		fragment(data, func(at int) []byte { return moofBox(at, 16) },
			// The base is the free atom, which stays; the run is placed 16
			// bytes after it, so moving the base moves the run.
			func(at int) []byte { return moofBox(at+n, 16) })
	}

	// Finalising appends an index of the whole file. Nothing more comes out,
	// and the decoder's input stays open.
	put(moovBox(48, 100, 200))
	expect("finished recording")
}

func TestTailMP4PassesIndexFirstThrough(t *testing.T) {
	ftyp := mp4Box("ftyp", []byte("isom0000"))
	empty := moovBox()
	files := map[string][][]byte{
		"faststart":     {ftyp, moovBox(len(ftyp) + len(moovBox(0)) + 8), mp4Box("mdat", []byte("data"))},
		"moof relative": {ftyp, empty, moofBox(-1, len(moofBox(-1, 0))+8), mp4Box("mdat", []byte("one")), moofBox(-1, len(moofBox(-1, 0))+8), mp4Box("mdat", []byte("two"))},
		"moof absolute": {ftyp, empty, moofBox(len(ftyp)+len(empty), len(moofBox(0, 0))+8), mp4Box("mdat", []byte("one"))},
		"not mp4":       {[]byte("\x1a\x45\xdf\xa3 some webm data")},
	}
	for name, boxes := range files {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f")
			want := bytes.Join(boxes, nil)
			if err := os.WriteFile(path, want, 0o600); err != nil {
				t.Fatal(err)
			}
			out, _ := tailTo(t, path)
			waitUntil(t, "the whole file", func() bool { return len(out.String()) >= len(want) })
			if out.String() != string(want) {
				t.Fatalf("got %q\nwant %q", out.String(), want)
			}
		})
	}
}

func TestMoveMP4Index(t *testing.T) {
	// A moof-relative run before the moof: data at 120, moof at 200, the
	// range starts at 100. The moof moves to 100 and the data up by its size.
	idx := moofBox(-1, 120-200)
	n := len(idx)
	ahead, err := moveMP4Index(idx, 200, 100, 0)
	if err != nil || ahead {
		t.Fatalf("ahead=%v err=%v", ahead, err)
	}
	if want := moofBox(-1, 120+n-100); !bytes.Equal(idx, want) {
		t.Fatalf("got %x\nwant %x", idx, want)
	}
	// 64-bit chunk offsets; only those in the range move.
	co := func(a, b int) []byte {
		return mp4Box("moov", mp4Box("trak", mp4Box("mdia", mp4Box("minf", mp4Box("stbl", mp4Box("co64", be32(0), be32(2), be64(a), be64(b)))))))
	}
	idx = co(150, 5000)
	n = len(idx)
	if ahead, err = moveMP4Index(idx, 200, 100, 0); err != nil || !ahead {
		t.Fatalf("ahead=%v err=%v", ahead, err)
	}
	if want := co(150+n, 5000); !bytes.Equal(idx, want) {
		t.Fatalf("got %x\nwant %x", idx, want)
	}
	// Malformed input is an error, never a panic.
	for _, whole := range [][]byte{moofBox(7, 9), moofBox(-1, 9), moovBox(1, 2, 3), co(1, 2)} {
		for i := range whole {
			for _, v := range []byte{0, 1, 0x7F, 0xFF} {
				bad := bytes.Clone(whole)
				bad[i] = v
				_, _ = moveMP4Index(bad, 200, 100, 0)
				_, _ = moveMP4Index(bad[:i], 200, 100, 0)
			}
		}
	}
	if _, err := moveMP4Index(mp4Box("moof", be32(999), []byte("traf")), 200, 100, 0); err == nil {
		t.Fatal("box larger than its parent accepted")
	}
}

func TestTailMP4RejectsGarbage(t *testing.T) {
	for name, junk := range map[string][]byte{
		"no type":  {0, 0, 0, 20, 1, 2, 3, 4, 0, 0, 0, 0},
		"bad size": append(be32(3), "moof...."...),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(path, append(mp4Box("ftyp", []byte("isom")), junk...), 0o600); err != nil {
				t.Fatal(err)
			}
			_, done := tailTo(t, path)
			select {
			case err := <-done:
				if err == nil || errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("garbage not noticed")
			}
		})
	}
}

// --- with real media ---

func requireMedia(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
}

// mp4Codec returns arguments for an encoder this ffmpeg has.
func mp4Codec(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), " libx264 ") {
		return []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency"}
	}
	return []string{"-c:v", "mpeg4"}
}

type fragment struct{ data, index []byte }

// gnomeLikeMP4 returns seconds of 1 frame/s video as the pieces GNOME
// Shell's pipeline writes (see mp4tail.go).
func gnomeLikeMP4(t *testing.T, source string, seconds int) (head []byte, frags []fragment) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.mp4")
	args := []string{"-f", "lavfi", "-i", source + "=size=320x240:rate=1", "-t", strconv.Itoa(seconds)}
	args = append(args, mp4Codec(t)...)
	// No empty_moov: the first moov describes the first fragment, as in GNOME's.
	args = append(args, "-g", "30", "-bf", "0", "-pix_fmt", "yuv420p", "-movflags", "frag_every_frame", path)
	ff(t, args...)
	head, frags = gnomeLayout(t, path)
	if len(frags) < seconds/2 {
		t.Fatalf("test recording has %d fragments for %d frames", len(frags), seconds)
	}
	return head, frags
}

// gnomeLayout rearranges ffmpeg's fragmented MP4, which has each index before
// its data, into the file header and fragments whose index follows the data.
func gnomeLayout(t *testing.T, path string) (head []byte, frags []fragment) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	free := mp4Box("free")
	pos := 0 // in the rearranged file
	var index []byte
	err = eachBox(b, func(typ string, box []byte, at int) error {
		switch typ {
		case "ftyp":
			head = append(head, box...)
			pos += len(box)
		case "moov", "moof":
			index = bytes.Clone(box)
		case "mdat":
			var err error
			if len(frags) == 0 {
				err = shiftChunks(index, pos+len(free)-at)
			} else {
				err = setMoofBase(index, pos, len(free)+8)
			}
			if err != nil {
				return err
			}
			fr := fragment{append(bytes.Clone(free), box...), index}
			frags = append(frags, fr)
			pos += len(fr.data) + len(fr.index)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return head, frags
}

func eachBox(b []byte, fn func(typ string, box []byte, at int) error) error {
	for at := 0; at < len(b); {
		size := int(binary.BigEndian.Uint32(b[at:]))
		if size < 8 || at+size > len(b) {
			return fmt.Errorf("bad box at %d", at)
		}
		if err := fn(string(b[at+4:at+8]), b[at:at+size], at); err != nil {
			return err
		}
		at += size
	}
	return nil
}

func setMoofBase(moof []byte, base, offset int) error {
	return mp4Boxes(moof[8:], func(typ string, traf []byte) error {
		if typ != "traf" {
			return nil
		}
		return mp4Boxes(traf, func(typ string, body []byte) error {
			switch typ {
			case "tfhd":
				if body[3]&1 == 0 {
					return errors.New("tfhd has no base offset")
				}
				copy(body[8:], be64(base))
			case "trun":
				copy(body[8:], be32(offset))
			}
			return nil
		})
	})
}

func shiftChunks(moov []byte, by int) error {
	var walk func(typ string, body []byte) error
	walk = func(typ string, body []byte) error {
		switch typ {
		case "moov", "trak", "mdia", "minf", "stbl":
			return mp4Boxes(body, walk)
		case "stco":
			for i := 8; i+4 <= len(body); i += 4 {
				copy(body[i:], be32(int(binary.BigEndian.Uint32(body[i:]))+by))
			}
		}
		return nil
	}
	return mp4Boxes(moov, walk)
}

// writeLikeGNOME appends one fragment: the mdat header has size 0 until its
// data is written, and the index comes last.
func writeLikeGNOME(f *os.File, fr fragment) error {
	at, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	placeholder := bytes.Clone(fr.data)
	copy(placeholder[8:], be32(0))
	half := len(placeholder) / 2
	if _, err := f.Write(placeholder[:half]); err != nil {
		return err
	}
	time.Sleep(3 * time.Millisecond)
	if _, err := f.Write(placeholder[half:]); err != nil {
		return err
	}
	if _, err := f.WriteAt(fr.data[8:12], at+8); err != nil {
		return err
	}
	_, err = f.Write(fr.index)
	return err
}

func (f *frameFollower) frames() int { _, seq := f.Latest(); return int(seq) }

// follow runs a follower over path and checks, at the end of the test, that
// it stops promptly and leaves no process behind.
func follow(t *testing.T, path string, logf func(string, ...any)) *frameFollower {
	t.Helper()
	f := newFollower(path, logf)
	runFollower(t, f)
	return f
}

func newFollower(path string, logf func(string, ...any)) *frameFollower {
	return &frameFollower{ffmpeg: "ffmpeg", every: time.Second, poll: 20 * time.Millisecond, in: logTo(logf), current: func() string { return path }}
}

func runFollower(t *testing.T, f *frameFollower) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("follower did not stop")
		}
		if n := decoders(t); n != 0 {
			t.Errorf("%d decoder processes left", n)
		}
	})
}

// decoders counts this process's ffmpeg children that read from a pipe.
func decoders(t *testing.T) int {
	t.Helper()
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	n := 0
	for _, p := range stats {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		_, rest, _ := strings.Cut(string(b), ") ")
		if fields := strings.Fields(rest); len(fields) < 2 || fields[1] != strconv.Itoa(os.Getpid()) {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join(filepath.Dir(p), "cmdline"))
		if strings.Contains(string(cmdline), "-i\x00pipe:0\x00") {
			n++
		}
	}
	return n
}

func wholeFile(head []byte, frags []fragment) []byte {
	b := bytes.Clone(head)
	for _, f := range frags {
		b = append(append(b, f.data...), f.index...)
	}
	return b
}

// lastFrame decodes a finished copy of the recording from the file, where
// ffmpeg can seek, and returns the number of frames and the last one.
func lastFrame(t *testing.T, recording []byte) (int, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "whole.mp4")
	if err := os.WriteFile(path, recording, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffmpeg", "-loglevel", "error", "-threads", "1", "-i", path, "-an", "-fps_mode", "passthrough",
		"-c:v", "mjpeg", "-q:v", "2", "-threads", "1", "-f", "image2pipe", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	var last []byte
	if err := readJPEGs(bytes.NewReader(out), maxFrameBytes, func(b []byte) { n++; last = b }); err != nil {
		t.Fatal(err)
	}
	return n, last
}

// TestFollowerReadsGrowingGNOMEMP4ToTheEnd is the regression test for the
// live view stopping about 64 KB into an MP4 recording (#27).
func TestFollowerReadsGrowingGNOMEMP4ToTheEnd(t *testing.T) {
	requireMedia(t)
	const seconds = 240
	head, frags := gnomeLikeMP4(t, "testsrc", seconds)
	whole := wholeFile(head, frags)
	total, last := lastFrame(t, whole)
	if total != seconds {
		t.Fatalf("test recording has %d frames, want %d", total, seconds)
	}

	// The same bytes through a plain pipe, as snoopy used to do it.
	cmd := exec.Command("ffprobe", "-v", "error", "-count_packets", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", "pipe:0")
	cmd.Stdin = bytes.NewReader(whole)
	out, _ := cmd.CombinedOutput()
	t.Logf("%d frames in %d bytes; ffprobe through a pipe: %s", total, len(whole), bytes.TrimSpace(out))

	dir := t.TempDir()
	rec, err := os.Create(filepath.Join(dir, "rec.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	if _, err := rec.Write(head); err != nil {
		t.Fatal(err)
	}
	f := follow(t, rec.Name(), t.Logf)
	for i, fr := range frags {
		if err := writeLikeGNOME(rec, fr); err != nil {
			t.Fatal(err)
		}
		if (i+1)%60 == 0 {
			// The picture keeps up with the file, not just at the end.
			waitUntil(t, fmt.Sprintf("frames up to fragment %d", i+1), func() bool { return f.frames() >= i-5 })
		}
	}
	waitUntil(t, "the last frame", func() bool { b, _ := f.Latest(); return bytes.Equal(b, last) })
	if n := f.frames(); n != total {
		t.Errorf("%d frames decoded, want %d", n, total)
	}
}

// TestFollowerFollowsFFmpegWriting follows files another process is writing.
func TestFollowerFollowsFFmpegWriting(t *testing.T) {
	requireMedia(t)
	const seconds, speed = 240, 48
	for name, args := range map[string][]string{
		"rec.mp4": append(mp4Codec(t), "-g", "2", "-bf", "0", "-pix_fmt", "yuv420p", "-movflags", "frag_keyframe"),
		"rec.webm": {"-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "16", "-g", "100000", "-auto-alt-ref", "0",
			"-lag-in-frames", "0", "-b:v", "300k", "-cluster_time_limit", "1000", "-live", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command("ffmpeg", append(append([]string{"-loglevel", "error", "-readrate", strconv.Itoa(speed),
				"-f", "lavfi", "-i", "testsrc=size=320x240:rate=1", "-t", strconv.Itoa(seconds)}, args...),
				"-flush_packets", "1", filepath.Join(dir, name))...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			f := follow(t, filepath.Join(dir, name), t.Logf)

			waitUntil(t, "frames while the file grows", func() bool { return f.frames() >= seconds/4 })
			select {
			case err := <-exited:
				t.Fatalf("writer finished early: %v %s", err, &stderr)
			default:
			}
			if err := <-exited; err != nil {
				t.Fatalf("writer: %v %s", err, &stderr)
			}
			waitUntil(t, "the frames at the end", func() bool { return f.frames() >= seconds-2 })
			if n := f.frames(); n > seconds {
				t.Errorf("%d frames from %d", n, seconds)
			}
		})
	}
}

// TestFollowerReopensReplacedRecording is the regression test for the live
// view staying on a deleted file (#27): GNOME Shell creates the recording,
// deletes it and creates it again under the same name.
func TestFollowerReopensReplacedRecording(t *testing.T) {
	requireMedia(t)
	head, frags := gnomeLikeMP4(t, "testsrc", 20)
	head2, frags2 := gnomeLikeMP4(t, "smptebars", 20)
	whole, whole2 := wholeFile(head, frags), wholeFile(head2, frags2)
	if len(whole2) >= len(whole) {
		t.Fatal("the second recording must be the smaller one")
	}
	_, want := lastFrame(t, whole2)
	webm := filepath.Join(t.TempDir(), "source.webm")
	gnomeLikeWebM(t, webm, 5)
	webmBytes, err := os.ReadFile(webm)
	if err != nil {
		t.Fatal(err)
	}
	webmFrames := selectedFrames(t, webm)

	tests := map[string]struct {
		first, second []byte
		frames        int // expected from first
		truncate      bool
		last          []byte
	}{
		"empty":       {nil, whole2, 0, false, want},
		"mid-stream":  {wholeFile(head, frags[:10]), whole2, 8, false, want},
		"truncated":   {whole, whole2, 15, true, want},
		"mp4 to webm": {wholeFile(head, frags[:10]), webmBytes, 8, false, webmFrames[len(webmFrames)-1]},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "rec.mp4")
			// Like GNOME, keep the first file open: its descriptor outlives it.
			w, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			if _, err := w.Write(tt.first); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var log []string
			f := follow(t, path, func(format string, a ...any) {
				mu.Lock()
				defer mu.Unlock()
				log = append(log, fmt.Sprintf(format, a...))
			})
			waitUntil(t, "the first file to be open", func() bool { return decoders(t) == 1 && f.frames() >= tt.frames })
			before := f.frames()

			if !tt.truncate {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				time.Sleep(100 * time.Millisecond) // several polls without the file
			}
			if err := os.WriteFile(path, tt.second, 0o600); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "frames of the new file", func() bool {
				b, _ := f.Latest()
				return f.frames() > before && bytes.Equal(b, tt.last)
			})
			waitUntil(t, "one decoder", func() bool { return decoders(t) == 1 })
			mu.Lock()
			defer mu.Unlock()
			if len(log) != 2 || !strings.Contains(log[0], "Following rec.mp4") || !strings.Contains(log[1], "was replaced") {
				t.Errorf("log = %q, want rec.mp4 followed and reopened, nothing else", log)
			}
		})
	}
}

// TestFollowerWithGStreamer runs against the muxer GNOME Shell uses, where
// it is installed.
func TestFollowerWithGStreamer(t *testing.T) {
	requireMedia(t)
	gst, err := exec.LookPath("gst-launch-1.0")
	if err != nil {
		t.Skip("gst-launch-1.0 not installed")
	}
	for _, el := range []string{"openh264enc", "h264parse", "mp4mux"} {
		if exec.Command("gst-inspect-1.0", el).Run() != nil {
			t.Skipf("GStreamer element %s not installed", el)
		}
	}
	// ball: small fragments; snow: fragments of megabytes, never in one write.
	for _, pattern := range []string{"ball", "snow"} {
		t.Run(pattern, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(gst, "-q", "videotestsrc", "is-live=true", "pattern="+pattern, "!", //nolint:gosec // test
				"video/x-raw,width=640,height=480,framerate=30/1", "!", "openh264enc", "complexity=low", "qp-max=26", "qp-min=26", "!",
				"h264parse", "!", "mp4mux", "fragment-duration=500", "fragment-mode=first-moov-then-finalise", "!",
				"filesink", "location="+filepath.Join(dir, "rec.mp4"))
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
			f := follow(t, filepath.Join(dir, "rec.mp4"), t.Logf)
			waitUntil(t, "12 s of frames", func() bool { return f.frames() >= 12 })
		})
	}
}
