package clip

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

// Errors of Cut.
var (
	ErrNothing = errors.New("there is no video in that time")
	ErrChanged = errors.New("the saved video changed while it was read")
)

const (
	// maxGap is the longest pause between two fragments that a clip bridges,
	// by showing the last picture for longer. The encoder needs a second or two
	// to start again, and the next file starts when the last one ends.
	maxGap = 5 * time.Second
	// maxHeader bounds the boxes that are read into memory to look at, and
	// maxFragment the ones that are copied, which are two seconds of video.
	maxHeader   = 1 << 20
	maxFragment = 64 << 20
)

// Library is a directory of saved video. It only reads, and is safe for
// concurrent use.
type Library struct {
	dir string
	// zone is that of the times in names. It is a function because
	// time.Local may be replaced in tests.
	zone func() *time.Location

	mu   sync.Mutex
	seen map[string]known // by name
}

// known is what was found out about a file as it was then.
type known struct {
	size     int64
	modified time.Time
	file     Segment
	ok       bool
}

// NewLibrary returns the library in dir, which need not exist yet.
func NewLibrary(dir string) *Library {
	return &Library{dir: dir, zone: func() *time.Location { return time.Local }, seen: map[string]known{}}
}

// Segment is a saved file.
type Segment struct {
	ID         string // the name without the extension
	User       string
	Start, End time.Time
	Bytes      int64
}

// piece is one fragment of a file, with the movie data that follows it.
type piece struct {
	at, size   int64
	start, end time.Time
}

// contents is all that a cut needs to know about a file.
type contents struct {
	Segment
	sps, pps []byte
	scale    uint32
	pieces   []piece
}

var (
	oldNumber = regexp.MustCompile(`^(.+)_([2-9]|[1-9][0-9]+)$`)
	newNumber = regexp.MustCompile(`^(.+)` + again + `[0-9]+$`)
)

// parseName splits the name of a video. has reports whether there is a file of
// some name: until version 0.8, the second file of alex in the same second was
// called alex_2, which is also a fine name for a user.
func parseName(name string, has func(string) bool) (local, user string, ok bool) {
	base, isVideo := strings.CutSuffix(name, Ext)
	if !isVideo || len(base) < len(nameTime)+2 || base[len(nameTime)] != '_' {
		return "", "", false
	}
	local, user = base[:len(nameTime)], base[len(nameTime)+1:]
	if _, err := time.Parse(nameTime, local); err != nil {
		return "", "", false
	}
	if m := newNumber.FindStringSubmatch(user); m != nil {
		user = m[1]
	} else if m := oldNumber.FindStringSubmatch(user); m != nil && has(local+"_"+m[1]+Ext) {
		user = m[1]
	}
	return local, user, user == User(user)
}

// nameStart returns when a file with this local time in its name started. An
// hour of the year happens twice, when the clocks go back: then it is the one
// after which the file, which lasts for length, was finished when it was.
func nameStart(local string, zone *time.Location, length time.Duration, finished time.Time) time.Time {
	t, err := time.ParseInLocation(nameTime, local, zone)
	if err != nil {
		return time.Time{}
	}
	best, distance := t, t.Add(length).Sub(finished).Abs()
	for _, d := range []time.Duration{-time.Hour, time.Hour, -30 * time.Minute, 30 * time.Minute} {
		c := t.Add(d)
		if c.Format(nameTime) != local {
			continue
		}
		if x := c.Add(length).Sub(finished).Abs(); x < distance {
			best, distance = c, x
		}
	}
	return best
}

// travel is how far a name may be from the real time, because the computer was
// in another time zone.
const travel = 26 * time.Hour

// found is a file that has something from a span.
type found struct {
	Segment
	name, local string
	fi          fs.FileInfo
}

// each calls f with every file that may have something from a span, in the
// order of their names.
func (l *Library) each(ctx context.Context, from, to time.Time, user string, f func(found)) error {
	root, err := os.OpenRoot(l.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return err
	}
	slices.Sort(names)
	has := func(name string) bool { _, ok := slices.BinarySearch(names, name); return ok }
	l.mu.Lock()
	for name := range l.seen {
		if !has(name) {
			delete(l.seen, name)
		}
	}
	l.mu.Unlock()
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		local, who, ok := parseName(name, has)
		if !ok || user != "" && who != User(user) {
			continue
		}
		start, err := time.ParseInLocation(nameTime, local, l.zone())
		if err != nil || !start.Add(-travel).Before(to) {
			continue
		}
		fi, err := root.Lstat(name)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		// It was written to until the end of what it shows.
		if !fi.ModTime().Add(time.Minute).After(from) {
			continue
		}
		f(found{Segment{ID: strings.TrimSuffix(name, Ext), User: who, Bytes: fi.Size()}, name, local, fi})
	}
	return nil
}

// Segments lists the files with video from a span, ordered by time.
func (l *Library) Segments(ctx context.Context, from, to time.Time, user string) ([]Segment, error) {
	files, err := l.find(ctx, from, to, user)
	out := make([]Segment, len(files))
	for i, f := range files {
		out[i] = f.Segment
	}
	return out, err
}

func (l *Library) find(ctx context.Context, from, to time.Time, user string) ([]found, error) {
	var out []found
	err := l.each(ctx, from, to, user, func(f found) {
		l.mu.Lock()
		k, have := l.seen[f.name]
		l.mu.Unlock()
		if !have || k.size != f.fi.Size() || !k.modified.Equal(f.fi.ModTime()) {
			c, err := l.read(f)
			k = known{size: f.fi.Size(), modified: f.fi.ModTime(), ok: err == nil, file: c.Segment}
			l.mu.Lock()
			l.seen[f.name] = k
			l.mu.Unlock()
		}
		if k.ok && k.file.Start.Before(to) && k.file.End.After(from) {
			f.Segment = k.file
			out = append(out, f)
		}
	})
	slices.SortStableFunc(out, func(a, b found) int { return a.Start.Compare(b.Start) })
	return out, err
}

func (l *Library) open(name string) (*os.File, error) {
	root, err := os.OpenRoot(l.dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Open(name)
}

// read finds the fragments of a file. It may still be written to: what is not
// whole yet is left out.
func (l *Library) read(file found) (contents, error) {
	c := contents{Segment: file.Segment}
	f, err := l.open(file.name)
	if err != nil {
		return c, err
	}
	defer func() { _ = f.Close() }()
	type timed struct {
		piece
		base, duration uint64
		wall           time.Time // zero if the file does not say
	}
	var all []timed
	var ref struct {
		at    time.Time
		media uint64
	}
	// A fragment with its boxes in front takes one read.
	buf := make([]byte, 4096)
	size := file.fi.Size()
	for at := int64(0); at+8 <= size; {
		n, err := f.ReadAt(buf, at)
		if n < 8 {
			return c, err
		}
		whole := int64(binary.BigEndian.Uint32(buf))
		if whole < 8 || whole > size-at {
			break // not whole, or not ours
		}
		body := func(limit int64) ([]byte, error) {
			if whole > limit {
				return nil, errFragment
			}
			if whole <= int64(n) {
				return buf[:whole], nil
			}
			b := make([]byte, whole)
			_, err := f.ReadAt(b, at)
			return b, err
		}
		switch kind := string(buf[4:8]); kind {
		case "moov":
			if c.scale != 0 {
				return c, errFragment
			}
			b, err := body(maxHeader)
			if err != nil {
				return c, err
			}
			if err := c.header(b); err != nil {
				return c, err
			}
		case "prft":
			if b, err := body(referenceSize); err == nil {
				if t, media, ok := reference(b[8:]); ok {
					ref.at, ref.media = t, media
				}
			}
		case "moof":
			b, err := body(maxHeader)
			if err != nil {
				return c, err
			}
			fr, err := parseFragment(b)
			if err != nil {
				return c, err
			}
			var next [8]byte
			if at+whole+8 > size {
				break
			}
			if _, err := f.ReadAt(next[:], at+whole); err != nil {
				return c, err
			}
			data := int64(binary.BigEndian.Uint32(next[:]))
			if string(next[4:]) != "mdat" || data < 8 || whole+data > maxFragment {
				return c, errFragment
			}
			if at+whole+data > size {
				break
			}
			t := timed{piece: piece{at: at, size: whole + data}, base: fr.base, duration: fr.duration}
			if !ref.at.IsZero() && fr.base >= ref.media {
				t.wall = ref.at.Add(length(fr.base - ref.media))
			}
			all = append(all, t)
			whole += data
		}
		at += whole
	}
	if len(all) == 0 || c.scale == 0 {
		return c, ErrNothing
	}
	last := all[len(all)-1]
	begin := nameStart(file.local, l.zone(), length(last.base+last.duration), file.fi.ModTime())
	for _, t := range all {
		if t.wall.IsZero() {
			t.wall = begin.Add(length(t.base))
		}
		t.start = t.wall.Truncate(time.Millisecond).UTC()
		t.end = t.start.Add(length(t.duration).Truncate(time.Millisecond))
		c.pieces = append(c.pieces, t.piece)
	}
	c.Start, c.End = c.pieces[0].start, c.pieces[0].end
	for _, p := range c.pieces {
		if p.end.After(c.End) {
			c.End = p.end
		}
	}
	return c, nil
}

func (c *contents) header(moov []byte) error {
	// The library wants the box that says what kind of file it is as well.
	ftyp := []byte("\x00\x00\x00\x10ftypmp42\x00\x00\x00\x01")
	var in fmp4.Init
	if err := in.Unmarshal(bytes.NewReader(slices.Concat(ftyp, moov))); err != nil {
		return fmt.Errorf("MP4 header: %w", err)
	}
	if len(in.Tracks) != 1 || in.Tracks[0].TimeScale != TimeScale {
		return errors.New("MP4 header: not one of our files")
	}
	h, ok := in.Tracks[0].Codec.(*codecs.H264)
	if !ok {
		return errors.New("MP4 header: not H.264")
	}
	c.sps, c.pps, c.scale = bytes.Clone(h.SPS), bytes.Clone(h.PPS), TimeScale
	return nil
}

// Cut is a part of the saved video, ready to be written as one MP4 file.
type Cut struct {
	User string
	// Start and End are the time that it covers. Start is at a keyframe.
	Start, End time.Time
	// Next is the time of the next picture in the span that was asked for, or
	// zero if this is all. It is always after the start of that span.
	Next time.Time
	// Bytes is the size of the file.
	Bytes int64

	lib   *Library
	init  []byte
	parts []part
}

type part struct {
	file string
	piece
	base uint64
}

// Cut finds the video from a span, starting at the keyframe at or before from.
// A file can only have one user, one size of picture and no holes, so the cut
// ends where one of these changes; Next says where to go on.
func (l *Library) Cut(ctx context.Context, from, to time.Time, user string) (*Cut, error) {
	list, err := l.find(ctx, from, to, user)
	if err != nil {
		return nil, err
	}
	var files []contents
	for _, f := range list {
		// One that is gone by now is left out: the others may still do.
		if c, err := l.read(f); err == nil {
			files = append(files, c)
		}
	}

	c := &Cut{lib: l}
	var first *contents
	for i := range files {
		f := &files[i]
		for _, p := range f.pieces {
			if !p.end.After(from) || !p.start.Before(to) {
				continue
			}
			if first == nil {
				first = f
				c.User, c.Start, c.End = f.User, p.start, p.start
			}
			gap := p.start.Sub(c.End)
			if f.User != c.User || !bytes.Equal(f.sps, first.sps) || !bytes.Equal(f.pps, first.pps) || gap.Abs() > maxGap {
				next := p.start
				if next.Before(c.End) { // the clock was set back
					next = c.End
				}
				if p.end.After(next) && next.Before(to) {
					c.Next = next
					return c.finish(first)
				}
				continue
			}
			at := part{file: f.ID + Ext, piece: p, base: ticks(p.start.Sub(c.Start))}
			if n := len(c.parts); n > 0 {
				before := c.parts[n-1]
				at.base = max(at.base, before.base+ticks(before.end.Sub(before.start)))
			}
			c.parts = append(c.parts, at)
			if p.end.After(c.End) {
				c.End = p.end
			}
		}
	}
	if first == nil {
		return nil, ErrNothing
	}
	return c.finish(first)
}

func (c *Cut) finish(f *contents) (*Cut, error) {
	var err error
	if c.init, err = Init(f.sps, f.pps, c.Start); err != nil {
		return nil, err
	}
	c.Bytes = int64(len(c.init))
	for _, p := range c.parts {
		c.Bytes += referenceSize + p.size
	}
	return c, nil
}

// WriteTo writes the file, one fragment at a time. The time of a picture in it
// is Start plus the time of day that has passed since, also after a hole.
func (c *Cut) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(c.init)
	total := int64(n)
	if err != nil {
		return total, err
	}
	var f *os.File
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	open := ""
	var buf []byte
	for i, p := range c.parts {
		if p.file != open {
			if f != nil {
				_ = f.Close()
			}
			if f, err = c.lib.open(p.file); err != nil {
				return total, ErrChanged
			}
			open = p.file
		}
		buf = slices.Grow(buf[:0], int(p.size))[:p.size]
		if _, err := f.ReadAt(buf, p.at); err != nil {
			return total, ErrChanged
		}
		size := int64(binary.BigEndian.Uint32(buf))
		if size < 8 || size > p.size || string(buf[4:8]) != "moof" {
			return total, ErrChanged
		}
		fr, err := parseFragment(buf[:size])
		if err != nil {
			return total, ErrChanged
		}
		fr.patch(buf, uint32(i+1), p.base) //nolint:gosec // fewer fragments than that
		for _, b := range [][]byte{Reference(p.start, p.base), buf} {
			n, err := w.Write(b)
			if total += int64(n); err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

// Oldest returns when the oldest file was last written to.
func Oldest(dir string) (time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, false
	}
	var oldest time.Time
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && filepath.Ext(e.Name()) == Ext && (oldest.IsZero() || fi.ModTime().Before(oldest)) {
			oldest = fi.ModTime()
		}
	}
	return oldest, !oldest.IsZero()
}
