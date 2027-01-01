package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"
)

// GNOME Shell's H.264 pipelines write MP4 with GStreamer's
//
//	mp4mux fragment-duration=500 fragment-mode=first-moov-then-finalise
//
// (js/dbusServices/screencast/screencastService.js). While it is being
// recorded such a file looks like
//
//	ftyp free mdat moov  free mdat moof  free mdat moof  ...
//
// that is, the index of a fragment (moov for the first, then moof) comes
// AFTER its data (gst_qt_mux_send_mdat_header and gst_qt_mux_pad_fragment_add_buffer
// in gstqtmux.c). That has two consequences for ffmpeg:
//
//   - Through a pipe it has to go back for every fragment's data, which works
//     only while the data is still in its read buffer. It stops with "partial
//     file" at the first fragment that is not: about 64 KB into the file on a
//     quiet screen, at once on a busy one.
//   - The header of the mdat being written has size 0 until its fragment ends.
//     ffmpeg takes 0 to mean "to the end of the file", so giving it the path
//     (file protocol, -follow 1) does not work either: it skips everything
//     after the first placeholder it meets.
//
// tailMP4 therefore only passes on finished boxes, and moves each index in
// front of the data it describes. The result is ordinary fragmented MP4 that
// needs no seeking.

const (
	// maxMP4Index bounds a moov or moof held in memory.
	maxMP4Index = 256 << 20
	mp4BoxHdr   = 8
)

// tailRecording copies the recording in f to w and keeps copying what is
// appended until ctx is done or w fails. MP4 is rearranged by tailMP4; any
// other container (WebM) is copied unchanged. The container is recognised by
// content, not by file name.
//
// With resume (MP4 only, may be nil) it leaves out everything between the
// file header and a later keyframe.
func tailRecording(ctx context.Context, w io.Writer, f *os.File, poll time.Duration, resume *mp4Resume) error {
	var head [mp4BoxHdr]byte
	for {
		n, err := f.ReadAt(head[:], 0)
		if n == len(head) {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if err := waitPoll(ctx, poll); err != nil {
			return err
		}
	}
	if string(head[4:8]) == "ftyp" {
		return tailMP4(ctx, w, f, poll, resume)
	}
	return tailFile(ctx, w, f, poll)
}

func waitPoll(ctx context.Context, poll time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(poll):
		return nil
	}
}

// tailMP4 writes the boxes of the growing MP4 in f to w. An mdat that comes
// before its index is held back until the index arrives, and is then written
// after it with the index's offsets adjusted. Files that already have the
// index first (ffmpeg's muxer, faststart) pass through unchanged.
func tailMP4(ctx context.Context, w io.Writer, f *os.File, poll time.Duration, resume *mp4Resume) error {
	var (
		off       int64      // next box
		held      int64 = -1 // start of the held-back range [held, off), or -1
		dataAhead bool       // the last index describes data that follows it
		seenMoov  bool
		skipped   int64 // bytes of f left out before off
	)
	if resume != nil {
		head, start, err := findMP4Keyframe(ctx, f, resume.past, poll)
		if err != nil {
			return err
		}
		resume.start = start
		if _, err := w.Write(head); err != nil {
			return err
		}
		off, seenMoov, skipped = start, true, start-int64(len(head))
	}
	for {
		typ, size, err := waitMP4Box(ctx, f, off, poll)
		if err != nil {
			return err
		}
		switch {
		case typ == "moov" && seenMoov:
			// The recording is finished: the muxer appended an index of the
			// whole file. Every fragment has been written already.
			<-ctx.Done()
			return ctx.Err()

		case typ == "moov" || typ == "moof":
			if size > maxMP4Index {
				return fmt.Errorf("MP4: %s of %d bytes at %d is too large", typ, size, off)
			}
			index := make([]byte, size)
			if _, err := f.ReadAt(index, off); err != nil {
				return err
			}
			start := off
			if held >= 0 {
				start = held
			}
			if dataAhead, err = moveMP4Index(index, off, start, skipped); err != nil {
				return fmt.Errorf("MP4: %s at %d: %w", typ, off, err)
			}
			if _, err := w.Write(index); err != nil {
				return err
			}
			if err := copyRange(w, f, start, off); err != nil {
				return err
			}
			held = -1
			seenMoov = seenMoov || typ == "moov"

		case held >= 0:
			// Joins the held-back range.
		case typ == "mdat" && !dataAhead:
			held = off
		default:
			if err := copyRange(w, f, off, off+size); err != nil {
				return err
			}
		}
		off += size
	}
}

func copyRange(w io.Writer, r io.ReaderAt, from, to int64) error {
	if from == to {
		return nil
	}
	n, err := io.Copy(w, io.NewSectionReader(r, from, to-from))
	if err == nil && n != to-from {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// waitMP4Box waits until the box at off is complete and returns its type and
// total size. The header is read again on every poll, because the muxer
// first writes size 0 and fills in the real size when the box ends.
func waitMP4Box(ctx context.Context, f *os.File, off int64, poll time.Duration) (string, int64, error) {
	for {
		fi, err := f.Stat()
		if err != nil {
			return "", 0, err
		}
		typ, size, err := readMP4Header(f, off, fi.Size())
		if err != nil {
			return "", 0, err
		}
		if size > 0 && size <= fi.Size()-off {
			return typ, size, nil
		}
		if err := waitPoll(ctx, poll); err != nil {
			return "", 0, err
		}
	}
}

// readMP4Header returns the type and total size of the box at off. The size
// is 0 if it is not known yet.
func readMP4Header(r io.ReaderAt, off, fileSize int64) (string, int64, error) {
	if fileSize-off < mp4BoxHdr {
		return "", 0, nil
	}
	var h [16]byte
	n := min(int64(len(h)), fileSize-off)
	if _, err := r.ReadAt(h[:n], off); err != nil {
		return "", 0, err
	}
	typ := string(h[4:8])
	for _, c := range h[4:8] {
		if c < 0x20 || c > 0x7E {
			return "", 0, fmt.Errorf("MP4: no box at %d (type %q)", off, typ)
		}
	}
	size, least := uint64(binary.BigEndian.Uint32(h[:4])), uint64(mp4BoxHdr)
	switch size {
	case 0: // placeholder
		return typ, 0, nil
	case 1: // 64-bit size
		if n < 16 {
			return typ, 0, nil
		}
		size, least = binary.BigEndian.Uint64(h[8:]), 16
	}
	if size < least || size > math.MaxInt64 {
		return "", 0, fmt.Errorf("MP4: %s at %d has bad size %d", typ, off, size)
	}
	return typ, int64(size), nil
}

// mp4Boxes calls fn with the type and body of each box in b. The bodies
// alias b.
func mp4Boxes(b []byte, fn func(typ string, body []byte) error) error {
	for len(b) >= mp4BoxHdr {
		size, hdr := uint64(binary.BigEndian.Uint32(b)), uint64(mp4BoxHdr)
		switch size {
		case 0:
			size = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return errMP4Truncated
			}
			size, hdr = binary.BigEndian.Uint64(b[8:]), 16
		}
		if size < hdr || size > uint64(len(b)) {
			return errMP4Truncated
		}
		if err := fn(string(b[4:8]), b[hdr:size]); err != nil {
			return err
		}
		b = b[size:]
	}
	return nil
}

var (
	errMP4Truncated = errors.New("malformed box")
	errMP4Offset    = errors.New("data offset out of range")
)

// moveMP4Index adjusts the data offsets in index, a whole moov or moof box
// found at off, for being written at start instead, with the bytes
// [start, off) after it. Those bytes move up by len(index); everything else
// in the file stays where it is. It reports whether index describes data
// outside that range, i.e. data still to come. Of what comes before start,
// skipped bytes are not written at all.
func moveMP4Index(index []byte, off, start, skipped int64) (dataAhead bool, err error) {
	m := mp4Mover{off: off, start: start, up: int64(len(index)), skipped: skipped}
	err = mp4Boxes(index, m.box)
	return m.ahead, err
}

type mp4Mover struct {
	off, start, up int64
	skipped        int64 // only for traf: nothing is skipped before a moov
	trafs          int
	ahead          bool
}

// moved reports whether the byte at the absolute offset pos moves.
func (m *mp4Mover) moved(pos int64) bool {
	if pos >= m.start && pos < m.off {
		return true
	}
	m.ahead = true
	return false
}

func (m *mp4Mover) box(typ string, body []byte) error {
	switch typ {
	case "moov", "trak", "mdia", "minf", "stbl", "moof":
		return mp4Boxes(body, m.box)
	case "traf":
		m.trafs++
		return m.traf(body)
	case "stco", "co64":
		return m.chunkOffsets(typ, body)
	}
	return nil
}

// chunkOffsets adjusts the absolute chunk offsets of a moov.
func (m *mp4Mover) chunkOffsets(typ string, b []byte) error {
	width := 4
	if typ == "co64" {
		width = 8
	}
	if len(b) < 8 {
		return errMP4Truncated
	}
	n := int64(binary.BigEndian.Uint32(b[4:]))
	b = b[8:]
	if n*int64(width) > int64(len(b)) {
		return errMP4Truncated
	}
	for ; n > 0; n, b = n-1, b[width:] {
		if width == 8 {
			if pos := int64(binary.BigEndian.Uint64(b)); m.moved(pos) { //nolint:gosec // out of range means not moved
				binary.BigEndian.PutUint64(b, uint64(pos+m.up)) //nolint:gosec // both positive
			}
			continue
		}
		if pos := int64(binary.BigEndian.Uint32(b)); m.moved(pos) {
			if pos+m.up > math.MaxUint32 {
				return errMP4Offset
			}
			binary.BigEndian.PutUint32(b, uint32(pos+m.up)) //nolint:gosec // checked above
		}
	}
	return nil
}

// traf adjusts one track fragment. Its runs (trun) are placed relative to an
// absolute base in tfhd (GStreamer), or relative to the start of the moof.
func (m *mp4Mover) traf(b []byte) error {
	const (
		tfhdBase       = 0x000001
		tfhdBaseIsMoof = 0x020000
		trunOffset     = 0x000001
	)
	var (
		base     = m.off
		explicit []byte // tfhd's base_data_offset
		// Without a base, a later track continues where the previous one
		// ended and so moves along with it.
		relative = m.trafs == 1
		runs     int
	)
	return mp4Boxes(b, func(typ string, body []byte) error {
		if typ != "tfhd" && typ != "trun" {
			return nil
		}
		if len(body) < 8 {
			return errMP4Truncated
		}
		flags := binary.BigEndian.Uint32(body)
		if typ == "tfhd" {
			switch {
			case flags&tfhdBase != 0:
				if len(body) < 16 {
					return errMP4Truncated
				}
				explicit = body[8:16]
				base = int64(binary.BigEndian.Uint64(explicit)) //nolint:gosec // out of range means not moved
			case flags&tfhdBaseIsMoof != 0:
				relative = true
			}
			return nil
		}
		runs++
		var rel int64
		if flags&trunOffset != 0 {
			if len(body) < 12 {
				return errMP4Truncated
			}
			rel = int64(int32(binary.BigEndian.Uint32(body[8:]))) //nolint:gosec // signed field
		}
		switch {
		case explicit != nil:
			// Moving the base moves all its runs.
			if runs == 1 {
				to := base - m.skipped
				if m.moved(base + rel) {
					to += m.up
				}
				if m.skipped > 0 && to < 0 {
					return errMP4Offset
				}
				binary.BigEndian.PutUint64(explicit, uint64(to)) //nolint:gosec // checked, or as it was
			}
		case relative && flags&trunOffset != 0:
			to := rel + (m.off - m.start) // the moof itself moves down
			if m.moved(base + rel) {
				to += m.up
			}
			if to > math.MaxInt32 {
				return errMP4Offset
			}
			binary.BigEndian.PutUint32(body[8:], uint32(int32(to))) //nolint:gosec // checked above
		}
		return nil
	})
}

// mp4Resume asks tailMP4 to start at a keyframe instead of at the beginning.
type mp4Resume struct {
	past  int64 // the keyframe's fragment must start after this offset
	start int64 // set by tailMP4: where it does start; 0 if none was found
}

// findMP4Keyframe looks for the last fragment in f that starts after past and
// with a keyframe, waiting for one if there is none yet. Decoding can begin
// there. It returns the offset and what has to come before it: the file header
// and the codec parameters, without the first fragment's samples, which some
// muxers describe in the same box.
func findMP4Keyframe(ctx context.Context, f *os.File, past int64, poll time.Duration) (head []byte, start int64, err error) {
	var (
		off       int64
		held      int64 = -1
		dataAhead bool
		seenMoov  bool
	)
	for {
		fi, err := f.Stat()
		if err != nil {
			return nil, 0, err
		}
		typ, size, err := readMP4Header(f, off, fi.Size())
		if err != nil {
			return nil, 0, err
		}
		if size == 0 || size > fi.Size()-off || (typ == "moov" && seenMoov) { // the end, for now or for good
			if start > 0 {
				return head, start, nil
			}
			if err := waitPoll(ctx, poll); err != nil {
				return nil, 0, err
			}
			continue
		}
		switch typ {
		case "ftyp", "moov", "moof":
			if size > maxMP4Index {
				return nil, 0, fmt.Errorf("MP4: %s of %d bytes at %d is too large", typ, size, off)
			}
			box := make([]byte, size)
			if _, err := f.ReadAt(box, off); err != nil {
				return nil, 0, err
			}
			if typ == "ftyp" {
				head = append(head, box...)
				break
			}
			at := off
			if held >= 0 {
				at = held
			}
			held = -1
			key := typ == "moof" && mp4StartsWithKeyframe(box)
			if dataAhead, err = moveMP4Index(box, off, at, 0); err != nil { // box is only needed for this
				return nil, 0, fmt.Errorf("MP4: %s at %d: %w", typ, off, err)
			}
			switch {
			case typ == "moov":
				seenMoov = true
				if err := dropMP4Samples(box); err != nil {
					return nil, 0, fmt.Errorf("MP4: moov at %d: %w", off, err)
				}
				head = append(head, box...)
			case key && seenMoov && at > past:
				start = at
			}
		case "mdat":
			if held < 0 && !dataAhead {
				held = off
			}
		}
		off += size
	}
}

// mp4StartsWithKeyframe reports whether the first sample of moof, a whole
// box, is marked as one that can be decoded by itself.
func mp4StartsWithKeyframe(moof []byte) bool {
	const notSync = 0x00010000 // sample_is_non_sync_sample
	var (
		flags       uint32
		known, done bool
	)
	field := func(b []byte, at int) {
		if at+4 <= len(b) {
			flags, known = binary.BigEndian.Uint32(b[at:]), true
		}
	}
	var box func(typ string, b []byte) error
	box = func(typ string, b []byte) error {
		if done || ((typ == "tfhd" || typ == "trun") && len(b) < 8) {
			return nil
		}
		switch typ {
		case "moof", "traf":
			return mp4Boxes(b, box)
		case "tfhd": // default_sample_flags, after the optional fields before it
			has := binary.BigEndian.Uint32(b)
			if has&0x20 != 0 {
				at := 8
				for _, o := range []struct {
					bit  uint32
					size int
				}{{1, 8}, {2, 4}, {8, 4}, {0x10, 4}} {
					if has&o.bit != 0 {
						at += o.size
					}
				}
				field(b, at)
			}
		case "trun":
			done = true
			has := binary.BigEndian.Uint32(b)
			at := 8
			if has&1 != 0 { // data offset
				at += 4
			}
			switch {
			case has&4 != 0: // first_sample_flags
				field(b, at)
			case has&0x400 != 0: // flags of each sample, after its duration and size
				if has&0x100 != 0 {
					at += 4
				}
				if has&0x200 != 0 {
					at += 4
				}
				field(b, at)
			}
		}
		return nil
	}
	return mp4Boxes(moof, box) == nil && done && known && flags&notSync == 0
}

// dropMP4Samples empties the sample tables of moov, a whole box, leaving the
// size of every box as it was.
func dropMP4Samples(moov []byte) error {
	var box func(typ string, b []byte) error
	box = func(typ string, b []byte) error {
		count := 4 // where the number of entries is
		switch typ {
		case "moov", "trak", "mdia", "minf", "stbl":
			return mp4Boxes(b, box)
		case "stsz":
			count = 8
		case "stts", "ctts", "stsc", "stco", "co64", "stss":
		default:
			return nil
		}
		if len(b) < count+4 {
			return errMP4Truncated
		}
		clear(b[count : count+4])
		return nil
	}
	return mp4Boxes(moov, box)
}
