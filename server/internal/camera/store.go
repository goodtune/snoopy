package camera

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"snoopy/internal/telemetry"
)

const (
	videoTimeScale = 90000
	// syncEvery is how often what was written is forced to the disk. Only
	// then is it reported as saved.
	syncEvery = 10 * time.Second
	// tidyEvery is how often old videos are looked for and the free space
	// is checked.
	tidyEvery = time.Minute
	// retryStore is the wait after a disk error.
	retryStore = 30 * time.Second
)

// saveFrame is one encoded frame on its way to the disk.
type saveFrame struct {
	au accessUnit
	at time.Time
	// user is whose session is on the screen, "" if there is nothing to
	// save (locked, or nobody is logged in).
	user string
}

// store saves the camera's video in a directory that only root and the
// service can open, so that the user it shows can neither watch nor delete
// it. Each file is a fragmented MP4, readable up to its last few seconds
// even after a crash or a power cut.
type store struct {
	dir     string
	segment time.Duration // length of one file
	keep    time.Duration // older files are deleted; 0 keeps them
	free    uint64        // bytes to leave free on the disk
	saved   func()        // the video up to about now is on the disk
	in      *instruments
	// freeBytes returns the free space in dir (statfs; faked in tests).
	freeBytes func(dir string) (uint64, error)

	queue   chan saveFrame
	dropped bool

	// The rest belongs to run.
	f          *os.File
	user       string
	sps, pps   []byte
	opened     time.Time
	written    uint64 // media time in the file so far
	seq        uint32
	gop        []saveFrame
	synced     time.Time
	tidied     time.Time
	notBefore  time.Time
	failed     bool
	outOfSpace bool
}

func newStore(cfg Config, saved func(), in *instruments) (*store, error) {
	if err := os.MkdirAll(cfg.VideoDir, 0o700); err != nil {
		return nil, fmt.Errorf("video directory: %w", err)
	}
	return &store{
		dir: cfg.VideoDir, segment: cfg.VideoSegment,
		keep: time.Duration(cfg.VideoDays) * 24 * time.Hour, free: uint64(cfg.VideoFreeGB) << 30, //nolint:gosec // validated
		saved: saved, in: in, freeBytes: freeBytes, queue: make(chan saveFrame, 256),
	}, nil
}

func freeBytes(dir string) (uint64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, err
	}
	return s.Bavail * uint64(s.Bsize), nil //nolint:gosec // a block size
}

// add hands over a frame. It never waits: a disk that cannot keep up must
// not hold up the live picture. It is called from one goroutine.
func (s *store) add(f saveFrame) {
	select {
	case s.queue <- f:
		s.dropped = false
	default:
		s.in.framesDropped.Add(context.Background(), 1)
		if !s.dropped {
			s.dropped = true
			s.in.log.Warn("saving video: the disk is too slow, frames are lost")
		}
	}
}

func (s *store) run(ctx context.Context) {
	s.in.log.Info("saving video", telemetry.LocalText("saving video in %s", s.dir))
	for {
		select {
		case <-ctx.Done():
			for len(s.queue) > 0 {
				s.frame(<-s.queue)
			}
			s.close(time.Now())
			return
		case f := <-s.queue:
			s.frame(f)
		}
	}
}

// frame collects frames into groups that start with a keyframe and writes a
// group when the next one starts, which is when its length is known.
func (s *store) frame(f saveFrame) {
	if !f.au.key {
		if len(s.gop) > 0 {
			s.gop = append(s.gop, f)
		}
		return
	}
	sps, pps := f.au.params()
	if sps == nil || pps == nil {
		sps, pps = s.sps, s.pps
	}
	if s.f != nil && (f.user != s.user || f.at.Sub(s.opened) >= s.segment || string(sps) != string(s.sps) || string(pps) != string(s.pps)) {
		s.close(f.at)
	} else {
		s.flush(f.at)
	}
	s.gop = s.gop[:0]
	if f.at.Sub(s.tidied) >= tidyEvery || f.at.Before(s.tidied) {
		s.tidied = f.at
		s.tidy(f.at)
	}
	s.sps, s.pps = sps, pps
	if f.user == "" || sps == nil || s.outOfSpace || f.at.Before(s.notBefore) {
		return
	}
	if s.f == nil {
		if err := s.open(f); err != nil {
			s.fail(f.at, err)
			return
		}
	}
	s.gop = append(s.gop, f)
}

func (s *store) fail(now time.Time, err error) {
	if !s.failed {
		s.in.log.Warn(fmt.Sprintf("saving video: %v; trying again every %s", err, retryStore))
	}
	s.failed = true
	s.notBefore = now.Add(retryStore)
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
	s.gop = s.gop[:0]
}

const videoExt = ".mp4"

// videoName is sortable by time and says whose session it shows.
func videoName(at time.Time, user string) string {
	user = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, user)
	return at.Format("2006-01-02_15-04-05") + "_" + user
}

func (s *store) open(first saveFrame) error {
	base := filepath.Join(s.dir, videoName(first.at, first.user))
	path := base + videoExt
	var f *os.File
	for i := 2; ; i++ {
		var err error
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // our own directory
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || i > 100 {
			return err
		}
		path = fmt.Sprintf("%s_%d%s", base, i, videoExt)
	}
	var b seekablebuffer.Buffer
	err := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: videoTimeScale, Codec: &codecs.H264{SPS: s.sps, PPS: s.pps}}}}.Marshal(&b)
	if err == nil {
		err = s.write(f, b.Bytes())
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	s.f, s.user, s.opened, s.written, s.seq, s.synced = f, first.user, first.at, 0, 0, first.at
	return nil
}

func (s *store) write(f *os.File, b []byte) error {
	n, err := f.Write(b)
	s.in.videoBytes.Add(context.Background(), int64(n))
	return err
}

// flush writes the collected group, which lasted until end.
func (s *store) flush(end time.Time) {
	if s.f == nil || len(s.gop) == 0 {
		return
	}
	var samples []*fmp4.Sample
	total := uint64(0)
	for i, f := range s.gop {
		next := end
		if i+1 < len(s.gop) {
			next = s.gop[i+1].at
		}
		payload, err := h264.AVCC(f.au.nals).Marshal()
		if err != nil {
			s.fail(end, err)
			return
		}
		// A clock that is set back or a sleep must not break the file.
		d := uint32(min(max(next.Sub(f.at), time.Millisecond), time.Minute) * videoTimeScale / time.Second) //nolint:gosec // at most a minute
		samples = append(samples, &fmp4.Sample{Duration: d, IsNonSyncSample: !f.au.key, Payload: payload})
		total += uint64(d)
	}
	s.seq++
	var b seekablebuffer.Buffer
	err := fmp4.Part{SequenceNumber: s.seq, Tracks: []*fmp4.PartTrack{{ID: 1, BaseTime: s.written, Samples: samples}}}.Marshal(&b)
	if err == nil {
		err = s.write(s.f, b.Bytes())
	}
	if err == nil && (end.Sub(s.synced) >= syncEvery || end.Before(s.synced)) {
		err = s.sync(end)
	}
	if err != nil {
		s.fail(end, err)
		return
	}
	s.written += total
	s.gop = s.gop[:0]
}

func (s *store) sync(now time.Time) error {
	if err := s.f.Sync(); err != nil {
		return err
	}
	s.synced = now
	if s.failed {
		s.failed = false
		s.in.log.Info("saving video again")
	}
	s.saved()
	return nil
}

func (s *store) close(now time.Time) {
	s.flush(now)
	if s.f == nil {
		return
	}
	err := s.sync(now)
	if cerr := s.f.Close(); err == nil {
		err = cerr
	}
	s.f = nil
	if err != nil {
		s.fail(now, err)
	}
}

// tidy deletes videos that are too old and, oldest first, as many as it
// takes to leave enough of the disk free. If that is not enough it stops
// saving until there is room again: a full disk would stop the computer.
func (s *store) tidy(now time.Time) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		s.in.log.Warn(fmt.Sprintf("saving video: %v", err))
		return
	}
	type video struct {
		path string
		at   time.Time
	}
	var videos []video
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && filepath.Ext(e.Name()) == videoExt {
			if p := filepath.Join(s.dir, e.Name()); s.f == nil || p != s.f.Name() {
				videos = append(videos, video{p, fi.ModTime()})
			}
		}
	}
	sort.Slice(videos, func(i, j int) bool { return videos[i].at.Before(videos[j].at) })
	remove := func(why string) bool {
		v := videos[0]
		videos = videos[1:]
		if err := os.Remove(v.path); err != nil {
			s.in.log.Warn(fmt.Sprintf("saving video: %v", err))
			return false
		}
		s.in.log.Info(fmt.Sprintf("deleted %s: %s", filepath.Base(v.path), why), "recording", filepath.Base(v.path))
		return true
	}
	for s.keep > 0 && len(videos) > 0 && now.Sub(videos[0].at) > s.keep {
		remove("older than the limit")
	}
	low := false
	for {
		n, err := s.freeBytes(s.dir)
		if err != nil {
			s.in.log.Warn(fmt.Sprintf("saving video: free space: %v", err))
			break
		}
		if low = n < s.free; !low || len(videos) == 0 {
			break
		}
		remove("the disk is nearly full")
	}
	if low != s.outOfSpace {
		if low {
			s.in.log.Error("NOT saving video: the disk is nearly full and there is no older video to delete")
			s.close(now)
		} else {
			s.in.log.Info("there is room to save video again")
		}
		s.outOfSpace = low
	}
}
