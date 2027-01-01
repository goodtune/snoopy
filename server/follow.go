package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// frameFollower keeps the newest frame of the recording in progress.
//
// GNOME Shell records H.264 in fragmented MP4 or VP8 in WebM, depending on
// which pipeline works on the machine. The VP8 one runs vp8enc with
// keyframe-mode=disabled: a segment has a single keyframe, its first frame,
// and every later frame depends on all the frames before it. No frame can be
// decoded without decoding the segment from its start, so a one-shot ffmpeg
// per capture cannot return a recent frame cheaply (and -sseof does not work
// on a file still being written: it has no duration, and ffmpeg then decodes
// the first frame).
//
// Instead one long-lived ffmpeg per segment decodes the file as GNOME
// appends to it, like `tail -f` (MP4 is rearranged on the way, see
// tailMP4), and writes at most one JPEG per second of
// recording (GNOME's pipewiresrc resends the last frame every second on a
// static screen, so the final state after a change is always emitted). The
// newest one goes to snoopy-camera (frames.Sender).
//
// Which file to follow comes from the record loop (currentRecording), never
// from looking in the directory: the newest file there may be from an earlier
// login, and would be shown and saved as if it were live. Until this
// process has recorded something there is no frame at all.
//
// A path is not enough to identify a segment: when GNOME's first pipeline
// fails, it deletes the file and creates it again under the same name a few
// seconds later. The decoder is therefore restarted when the file at the
// path is no longer the one it has open.
type frameFollower struct {
	ffmpeg string
	// every is the minimum recording time between emitted frames.
	every time.Duration
	// poll is how often to check for the next segment and how long the
	// reader waits at the end of the file for more data.
	poll time.Duration
	in   *instruments
	// backoff is the first wait before a failed decoder is started again; it
	// doubles up to a minute. Zero means 5 s.
	backoff time.Duration
	// current returns the recording in progress, or the last one, and "" if
	// this process has not started any (currentRecording.Path).
	current func() string
	// follow decodes one segment until its context is done; nil means
	// followFile (replaceable in tests).
	follow func(ctx context.Context, path string)

	mu     sync.Mutex
	latest []byte
	seq    uint64
	at     time.Time // when latest was decoded
}

// maxFrameBytes bounds one JPEG read from ffmpeg.
const maxFrameBytes = 32 << 20

// Latest returns the newest frame (nil before the first) and a sequence
// number that changes with every new frame.
func (f *frameFollower) Latest() ([]byte, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.latest, f.seq
}

// LastFrame returns the sequence number of the newest frame and when it was
// decoded (the zero time before the first).
func (f *frameFollower) LastFrame() (uint64, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq, f.at
}

func (f *frameFollower) set(jpeg []byte) {
	f.mu.Lock()
	f.latest = jpeg
	f.seq++
	f.at = time.Now()
	f.mu.Unlock()
	f.in.framesDecoded.Add(context.Background(), 1)
}

// Run follows the current segment until ctx is done.
func (f *frameFollower) Run(ctx context.Context) {
	var (
		following string
		stop      context.CancelFunc
		done      chan struct{}
	)
	defer func() {
		if stop != nil {
			stop()
			<-done
		}
	}()
	t := time.NewTicker(f.poll)
	defer t.Stop()
	for {
		if p := f.current(); p != following {
			if stop != nil {
				stop()
				<-done
			}
			following = p
			fctx, cancel := context.WithCancel(ctx)
			stop = cancel
			done = make(chan struct{})
			follow := f.follow
			if follow == nil {
				follow = f.followFile
			}
			go func() { defer close(done); follow(fctx, p) }()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// currentRecording tells the live view which file the record loop is writing.
type currentRecording struct{ path atomic.Pointer[string] }

// Set announces a recording that has started.
func (c *currentRecording) Set(path string) { c.path.Store(&path) }

// Path returns the recording announced last, or "" before the first.
func (c *currentRecording) Path() string {
	if p := c.path.Load(); p != nil {
		return *p
	}
	return ""
}

// errReplaced ends a decoder whose file is no longer the one at its path.
var errReplaced = errors.New("recording file replaced")

// maxSameFailure is how many decoders may stop at the same frame before the
// rest of the recording is no longer expected to decode from there.
const maxSameFailure = 3

// followFile decodes path until ctx is done. It restarts ffmpeg from the
// start of the file: at once if the file was replaced, with backoff if
// decoding fails. Frames that were shown already are not shown again.
//
// If decoding keeps failing at the same frame it says so once. From then on it
// continues from the newest keyframe, which MP4 has every few seconds to
// minutes. GNOME's WebM has none after its first frame, so there it can only
// keep trying until the next recording.
func (f *frameFollower) followFile(ctx context.Context, path string) {
	first := f.backoff
	if first <= 0 {
		first = 5 * time.Second
	}
	file := recordingAttr(path)
	f.in.log.Info(fmt.Sprintf("Following %s for the live view", filepath.Base(path)), file)
	var (
		backoff = first
		shown   int // frames decoded from the start of this file so far
		same    int // decoders that stopped without getting any further
		resume  *mp4Resume
	)
	for {
		n, err := f.decode(ctx, path, shown, resume)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errReplaced) {
			f.in.decoderRestarts.Add(ctx, 1, restartReason("replaced"))
			f.in.log.Info(fmt.Sprintf("%s was replaced, following the new file for the live view", filepath.Base(path)), file)
			backoff, shown, same, resume = first, 0, 0, nil
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			f.in.decoderRestarts.Add(ctx, 1, restartReason("failed"))
		}
		wait := backoff
		switch {
		case errors.Is(err, fs.ErrNotExist):
			wait = f.poll // deleted, perhaps about to be created again
		case resume != nil:
			resume = &mp4Resume{past: max(resume.past, resume.start)}
			backoff = min(backoff*2, time.Minute)
		default:
			if n > shown {
				shown, same = n, 0
			}
			same++
			backoff = min(backoff*2, time.Minute)
			switch {
			case same < maxSameFailure:
				f.in.log.Warn(fmt.Sprintf("Live view decoder for %s stopped, restarting in %s: %v", filepath.Base(path), wait, err), file)
			case same == maxSameFailure && isMP4(path):
				f.in.log.Warn(fmt.Sprintf("WARNING: live view decoder for %s keeps stopping after %d frames, continuing from the newest keyframe: %v", filepath.Base(path), shown, err), file)
				shown = 0 // counted from another start from now on
				resume, wait, backoff = &mp4Resume{}, f.poll, first
			case same == maxSameFailure:
				f.in.log.Warn(fmt.Sprintf("WARNING: live view decoder for %s keeps stopping after %d frames, the picture may stay as it is until the next recording: %v", filepath.Base(path), shown, err), file)
			}
		}
		if waitPoll(ctx, wait) != nil {
			return
		}
	}
}

func restartReason(why string) metric.AddOption {
	return metric.WithAttributes(attribute.String("reason", why))
}

func isMP4(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	typ, _, err := readMP4Header(f, 0, mp4BoxHdr)
	return err == nil && typ == "ftyp"
}

// decoderArgs are ffmpeg's arguments to turn a recording on its input into
// JPEGs on its output, at most one per every of recording.
func decoderArgs(every time.Duration) []string {
	return []string{
		"-hide_banner", "-loglevel", "error",
		// One thread for the decoder and for the encoder: frame threading
		// holds back the newest frames until more arrive, which on a static
		// screen (one frame a second) would delay the picture by seconds.
		"-threads", "1",
		"-i", "pipe:0",
		"-an", "-vf", fmt.Sprintf("select='isnan(prev_selected_t)+gte(t-prev_selected_t,%g)'", every.Seconds()),
		"-fps_mode", "passthrough",
		// Without this the encoder counts time in frames at the rate that
		// ffmpeg guesses from the first ones. On a screen that is still when
		// the recording starts the guess is too low (0.84 for frames 1.0015 s
		// apart, the first after 1.19 s), two frames get the same time, and
		// ffmpeg ends with "Invalid pts (4) <= last (4)", in every version
		// tried from 6.1 to 9.0. In milliseconds, frames that select keeps
		// apart cannot collide. The keyword "demux" would do as well, but
		// numbers have been accepted for longer.
		"-enc_time_base", "1:1000",
		"-c:v", "mjpeg", "-q:v", "2", "-threads", "1",
		"-f", "image2pipe", "pipe:1",
	}
}

// openedFile tells whether the file at a path is still the one opened. The
// file must stay open meanwhile, so that its inode number is not reused.
type openedFile struct {
	path string
	info os.FileInfo
	mu   sync.Mutex
	size int64 // largest seen
}

// replaced reports whether another file took the opened one's place at the
// path, or it was truncated to be written again. A missing file does not
// count: it may be about to be created again.
func (o *openedFile) replaced() bool {
	fi, err := os.Stat(o.path)
	if err != nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !os.SameFile(fi, o.info) || fi.Size() < o.size {
		return true
	}
	o.size = fi.Size()
	return false
}

// decode runs one ffmpeg over path, fed by tailRecording, and stores each
// JPEG it writes, except the first shown ones. It returns how many there were,
// and errReplaced if the file at path changes identity. See tailRecording for
// resume.
func (f *frameFollower) decode(parent context.Context, path string, shown int, resume *mp4Resume) (frames int, err error) {
	file, err := os.Open(path)
	if err != nil {
		return frames, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return frames, err
	}
	opened := &openedFile{path: path, info: info, size: info.Size()}

	ctx, cancel := context.WithCancelCause(parent)
	var helpers sync.WaitGroup
	// Runs before file.Close: both helpers use the open file.
	defer func() { cancel(nil); helpers.Wait() }()

	cmd := exec.CommandContext(ctx, f.ffmpeg, decoderArgs(f.every)...) //nolint:gosec // ffmpeg from PATH, arguments fixed
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return frames, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return frames, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{b: &stderr, n: 4096}
	if err := cmd.Start(); err != nil {
		return frames, err
	}

	helpers.Go(func() {
		for waitPoll(ctx, f.poll) == nil {
			if opened.replaced() {
				cancel(errReplaced)
				return
			}
		}
	})
	fed := make(chan error, 1)
	helpers.Go(func() {
		fed <- tailRecording(ctx, stdin, file, f.poll, resume)
		_ = stdin.Close()
	})
	readErr := readJPEGs(stdout, maxFrameBytes, func(jpeg []byte) {
		if frames++; frames > shown {
			f.set(jpeg)
		}
	})
	if readErr != nil {
		cancel(readErr) // ffmpeg would block on the unread output
	}
	waitErr := cmd.Wait()
	if parent.Err() != nil {
		return frames, parent.Err()
	}
	if cause := context.Cause(ctx); cause != nil {
		return frames, cause
	}
	if opened.replaced() { // noticed by ffmpeg or the feeder first
		return frames, errReplaced
	}
	cancel(nil)
	// ffmpeg going away breaks the pipe or, if the feeder was waiting for
	// data, cancels it; anything else is a problem with the recording.
	if err := <-fed; err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, context.Canceled) {
		return frames, fmt.Errorf("read recording: %w", err)
	}
	if waitErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return frames, fmt.Errorf("%w: %s", waitErr, msg)
		}
		return frames, waitErr
	}
	return frames, errors.New("ffmpeg exited")
}

// tailFile copies r to w and keeps copying what is appended to r, checking
// every poll at the end of the data, until ctx is done or w fails.
func tailFile(ctx context.Context, w io.Writer, r io.Reader, poll time.Duration) error {
	buf := make([]byte, 256<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if err := waitPoll(ctx, poll); err != nil {
			return err
		}
	}
}

// readJPEGs splits a stream of concatenated baseline/progressive JPEG
// images (ffmpeg -f image2pipe -c:v mjpeg) and calls emit with each one.
// It returns nil at a clean end of stream.
func readJPEGs(r io.Reader, maxBytes int, emit func([]byte)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		img, err := readJPEG(br, maxBytes)
		if err != nil {
			if errors.Is(err, io.EOF) && len(img) == 0 {
				return nil
			}
			return err
		}
		emit(img)
	}
}

// readJPEG reads one JPEG image, from SOI to EOI, walking its marker
// segments so that 0xFFD9 inside a segment is not mistaken for EOI.
func readJPEG(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var img []byte
	next := func() (byte, error) {
		c, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if len(img) >= maxBytes {
			return 0, fmt.Errorf("JPEG larger than %d bytes", maxBytes)
		}
		img = append(img, c)
		return c, nil
	}
	a, err := next()
	if err != nil {
		return img, err
	}
	b, err := next()
	if err != nil || a != 0xFF || b != 0xD8 {
		if err == nil {
			err = fmt.Errorf("not a JPEG (starts %02x %02x)", a, b)
		}
		return img, unexpected(err)
	}
	haveFF := false // the entropy-data scan already consumed a marker's 0xFF
	for {
		// Marker: 0xFF, optional fill bytes, then the code.
		c := byte(0xFF)
		if !haveFF {
			if c, err = next(); err != nil {
				return img, unexpected(err)
			}
			if c != 0xFF {
				return img, fmt.Errorf("JPEG: expected a marker, got %02x", c)
			}
		}
		haveFF = false
		for c == 0xFF {
			if c, err = next(); err != nil {
				return img, unexpected(err)
			}
		}
		switch {
		case c == 0xD9: // EOI
			return img, nil
		case c == 0x01 || (c >= 0xD0 && c <= 0xD7): // no length
			continue
		}
		hi, err := next()
		if err != nil {
			return img, unexpected(err)
		}
		lo, err := next()
		if err != nil {
			return img, unexpected(err)
		}
		n := int(hi)<<8 | int(lo)
		if n < 2 {
			return img, fmt.Errorf("JPEG: bad segment length %d", n)
		}
		for range n - 2 {
			if _, err := next(); err != nil {
				return img, unexpected(err)
			}
		}
		if c != 0xDA { // not SOS
			continue
		}
		// Entropy-coded data: 0xFF is followed by 0x00 (stuffing), a
		// restart marker, or the next marker.
		for {
			d, err := next()
			if err != nil {
				return img, unexpected(err)
			}
			if d != 0xFF {
				continue
			}
			e, err := br.Peek(1)
			if err != nil {
				return img, unexpected(err)
			}
			if e[0] == 0x00 || (e[0] >= 0xD0 && e[0] <= 0xD7) {
				if _, err := next(); err != nil {
					return img, unexpected(err)
				}
				continue
			}
			// A marker follows; its 0xFF is already read.
			haveFF = true
			break
		}
	}
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// limitedBuffer keeps the first n bytes written to it.
type limitedBuffer struct {
	b *bytes.Buffer
	n int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
