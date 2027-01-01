package camera

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// encoders are the ffmpeg H.264 encoders that can be used, best first.
// libx264 is absent from Fedora's ffmpeg-free, which has libopenh264.
var encoders = []string{"libx264", "libopenh264"}

const maxBitrateKbps = 4000

// keyframeSeconds is the time between keyframes, and so the longest a new
// viewer waits for a picture.
const keyframeSeconds = 2

func encoderArgs(enc string, w, h, fps int) []string {
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostats",
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "-s", fmt.Sprintf("%dx%d", w, h), "-framerate", strconv.Itoa(fps), "-i", "pipe:0",
		"-an", "-c:v", enc, "-profile:v", "high",
	}
	rate := strconv.Itoa(maxBitrateKbps) + "k"
	switch enc {
	case "libx264":
		args = append(args, "-preset", "veryfast", "-tune", "zerolatency", "-crf", "26",
			"-maxrate", rate, "-bufsize", strconv.Itoa(2*maxBitrateKbps)+"k", "-sc_threshold", "0")
	default:
		args = append(args, "-b:v", "2M", "-maxrate", rate)
	}
	return append(args,
		"-threads", "1", "-g", strconv.Itoa(keyframeSeconds*fps), "-bf", "0",
		// The pictures come from JPEGs, which use BT.601.
		"-color_range", "tv", "-colorspace", "smpte170m", "-color_primaries", "smpte170m", "-color_trc", "smpte170m",
		"-flush_packets", "1", "-f", "h264", "pipe:1")
}

// encoder turns a camera's pictures into H.264 at a constant frame rate.
// One ffmpeg runs for as long as the service does; the picture never
// changes size, so neither do the stream's parameters.
type encoder struct {
	ffmpeg    string
	names     []string
	w, h, fps int
	picture   func() *image.YCbCr // called for every frame
	publish   func(accessUnit)
	in        *instruments
	// minBackoff and maxBackoff bound the wait before a restart.
	minBackoff, maxBackoff time.Duration
}

// run keeps ffmpeg going until ctx is done. An encoder that produces
// nothing makes way for the next one.
func (e *encoder) run(ctx context.Context) {
	idx, delay := 0, e.minBackoff
	for {
		name := e.names[idx]
		e.in.log.Info(fmt.Sprintf("starting encoder %s at %dx%d, %d frames a second", name, e.w, e.h, e.fps))
		n, err := e.once(ctx, name)
		if ctx.Err() != nil {
			return
		}
		e.in.encoderRestarts.Add(ctx, 1)
		e.in.log.Warn(fmt.Sprintf("encoder %s stopped after %d frames: %v", name, n, err))
		if n > 0 {
			delay = e.minBackoff
		} else {
			idx = (idx + 1) % len(e.names)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, e.maxBackoff)
	}
}

func (e *encoder) once(parent context.Context, name string) (int, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.ffmpeg, encoderArgs(name, e.w, e.h, e.fps)...) //nolint:gosec // ffmpeg from PATH, arguments fixed
	var stderr tail
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		defer func() { _ = stdin.Close() }()
		e.feed(ctx, stdin)
	})
	n := e.drain(stdout)
	cancel()
	err = cmd.Wait()
	wg.Wait()
	if s := stderr.String(); s != "" {
		return n, errors.New(s)
	}
	if err == nil {
		err = errors.New("exited")
	}
	return n, err
}

// feed writes the current picture fps times a second.
func (e *encoder) feed(ctx context.Context, w io.Writer) {
	t := time.NewTicker(time.Second / time.Duration(e.fps))
	defer t.Stop()
	var buf []byte
	var last *image.YCbCr
	for {
		if p := e.picture(); p != last {
			buf, last = rawI420(p, buf), p
		}
		if _, err := w.Write(buf); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (e *encoder) drain(r io.Reader) int {
	var s splitter
	n := 0
	buf := make([]byte, 64<<10)
	for {
		k, err := r.Read(buf)
		for _, au := range s.push(buf[:k]) {
			e.publish(au)
			n++
		}
		if err != nil {
			return n
		}
	}
}

// tail keeps the end of what is written to it (ffmpeg's messages).
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if n := len(t.buf) - 1024; n > 0 {
		t.buf = t.buf[n:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// availableEncoders asks ffmpeg which of the encoders it has.
func availableEncoders(ctx context.Context, ffmpeg string) ([]string, error) {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-encoders").Output() //nolint:gosec // ffmpeg from PATH
	if err != nil {
		return nil, fmt.Errorf("list ffmpeg encoders: %w", err)
	}
	var have []string
	for _, e := range encoders {
		for line := range strings.Lines(string(out)) {
			if f := strings.Fields(line); len(f) > 1 && f[1] == e && f[0][0] == 'V' {
				have = append(have, e)
				break
			}
		}
	}
	if len(have) == 0 {
		return nil, fmt.Errorf("ffmpeg has no usable H.264 encoder (looked for %s)", strings.Join(encoders, ", "))
	}
	return have, nil
}
