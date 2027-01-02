// Package clip knows the camera's saved video: fragmented MP4 files with one
// H.264 track, one fragment for each group of pictures. It puts the time of day
// into new files (Init, Reference), finds out what the files of a directory
// cover (Library) and cuts a span out of them without decoding (Library.Cut).
//
// A fragment's time of day comes from the "prft" box in front of it. Files
// from before that box was written only have the local time in their name, to
// the second; from there on, the time within the file counts.
package clip

import (
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

const (
	// TimeScale is the number of ticks of media time in a second.
	TimeScale = 90000
	// TrackID is the ID of the only track.
	TrackID = 1
)

// Ext is the extension of a saved video.
const Ext = ".mp4"

// nameTime is how a file's name starts: the local time of its first picture.
const nameTime = "2006-01-02_15-04-05"

// again separates the number of another file of the same user and second. It
// cannot be part of a user's name. Up to version 0.9.0 it was "_".
const again = "~"

// User returns the name of a user as it appears in file names.
func User(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, name)
}

// Base is the name of a file that starts at at, in at's time zone, without the
// extension. It is sortable by time and says whose session it shows.
func Base(at time.Time, user string) string { return at.Format(nameTime) + "_" + User(user) }

// Numbered is what to call the n-th file with the same Base.
func Numbered(base string, n int) string { return base + again + strconv.Itoa(n) }

// secondsTo1970 is the distance between the epochs of MP4 (1904) and Unix, and
// ntpTo1970 that between NTP's (1900) and Unix.
const (
	secondsTo1970 = 2082844800
	ntpTo1970     = 2208988800
)

// Init returns the start of a file with one track, made at at.
func Init(sps, pps []byte, at time.Time) ([]byte, error) {
	var b seekablebuffer.Buffer
	err := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: TrackID, TimeScale: TimeScale, Codec: &codecs.H264{SPS: sps, PPS: pps}}}}.Marshal(&b)
	if err != nil {
		return nil, err
	}
	if n := stampHeaders(b.Bytes(), at); n != 3 {
		return nil, errors.New("unexpected MP4 header")
	}
	return b.Bytes(), nil
}

// stampHeaders sets the creation and modification time in the headers of the
// film, the track and the media, which the library leaves at zero, and
// returns how many it found. The fields have 32 bits, which last until 2040.
func stampHeaders(b []byte, at time.Time) int {
	sec := at.Unix() + secondsTo1970
	if sec < 0 || sec > math.MaxUint32 {
		sec = 0 // unknown
	}
	n := 0
	for box := range boxes(b) {
		switch box.kind {
		case "moov", "trak", "mdia":
			n += stampHeaders(box.body, at)
		case "mvhd", "tkhd", "mdhd":
			if len(box.body) >= 12 && box.body[0] == 0 {
				binary.BigEndian.PutUint32(box.body[4:], uint32(sec)) //nolint:gosec // checked above
				binary.BigEndian.PutUint32(box.body[8:], uint32(sec)) //nolint:gosec // checked above
				n++
			}
		}
	}
	return n
}

// referenceSize is the size of a Reference.
const referenceSize = 32

// Reference returns the box that goes in front of a fragment and says at what
// time of day its first picture, at media time media, left the encoder
// (ProducerReferenceTimeBox, ISO/IEC 14496-12, with flag 1).
func Reference(at time.Time, media uint64) []byte {
	b := make([]byte, referenceSize)
	binary.BigEndian.PutUint32(b, referenceSize)
	copy(b[4:], "prft")
	b[8], b[11] = 1, 1 // version 1, flags 1
	binary.BigEndian.PutUint32(b[12:], TrackID)
	binary.BigEndian.PutUint32(b[16:], uint32(at.Unix()+ntpTo1970))                             //nolint:gosec // NTP's era wraps around in 2036
	binary.BigEndian.PutUint32(b[20:], uint32(uint64(at.Nanosecond())<<32/uint64(time.Second))) //nolint:gosec // less than 1<<32
	binary.BigEndian.PutUint64(b[24:], media)
	return b
}

// reference reads the body of such a box. Times are whole milliseconds here,
// so that one can be written down and asked for again.
func reference(body []byte) (at time.Time, media uint64, ok bool) {
	if len(body) != referenceSize-8 || body[0] != 1 || binary.BigEndian.Uint32(body[4:]) != TrackID {
		return at, 0, false
	}
	sec := int64(binary.BigEndian.Uint32(body[8:])) - ntpTo1970
	if sec < 0 {
		sec += 1 << 32 // after 2036
	}
	ms := (uint64(binary.BigEndian.Uint32(body[12:]))*1000 + 1<<31) >> 32
	return time.UnixMilli(sec*1000 + int64(ms)).UTC(), binary.BigEndian.Uint64(body[16:]), true //nolint:gosec // at most 1000
}

type box struct {
	kind string
	at   int // of the box in the slice
	body []byte
}

// boxes walks over the boxes in b and stops at one that is not whole.
func boxes(b []byte) func(func(box) bool) {
	return func(yield func(box) bool) {
		for at := 0; at+8 <= len(b); {
			n := uint64(binary.BigEndian.Uint32(b[at:]))
			if n < 8 || n > uint64(len(b)-at) {
				return
			}
			end := at + int(n) //nolint:gosec // at most len(b)
			if !yield(box{string(b[at+4 : at+8]), at, b[at+8 : end]}) {
				return
			}
			at = end
		}
	}
}

// fragment is what a moof box says.
type fragment struct {
	base, duration uint64
	// Where, in the box, the sequence number and the base time are.
	seqAt, baseAt int
	wide          bool // the base time has 64 bits
}

// maxTicks bounds what a fragment says about its time: more than a century is
// nonsense, and would not fit into a time.Duration.
const maxTicks = 1 << 48

var errFragment = errors.New("unexpected MP4 fragment")

// parseFragment reads a moof box with one track.
func parseFragment(moof []byte) (fragment, error) {
	var f fragment
	tracks, runs := 0, 0
	for top := range boxes(moof[8:]) {
		switch top.kind {
		case "mfhd":
			if len(top.body) < 8 {
				return f, errFragment
			}
			f.seqAt = 8 + top.at + 8 + 4
		case "traf":
			tracks++
			var deflt uint32 // duration of a sample, if the run does not say
			for b := range boxes(top.body) {
				if len(b.body) < 8 {
					return f, errFragment
				}
				flags, rest := binary.BigEndian.Uint32(b.body)&0xffffff, b.body[4:]
				switch b.kind {
				case "tfhd":
					at := 4 // after the track's ID
					for _, optional := range [][2]uint32{{1, 8}, {2, 4}} {
						if flags&optional[0] != 0 {
							at += int(optional[1])
						}
					}
					if flags&8 != 0 {
						if len(rest) < at+4 {
							return f, errFragment
						}
						deflt = binary.BigEndian.Uint32(rest[at:])
					}
				case "tfdt":
					f.baseAt = 8 + top.at + 8 + b.at + 8 + 4
					if f.wide = b.body[0] == 1; f.wide {
						if len(rest) < 8 {
							return f, errFragment
						}
						f.base = binary.BigEndian.Uint64(rest)
					} else {
						f.base = uint64(binary.BigEndian.Uint32(rest))
					}
				case "trun":
					d, err := runDuration(flags, rest, deflt)
					if err != nil {
						return f, err
					}
					f.duration += d
					runs++
				}
			}
		}
	}
	if tracks != 1 || runs == 0 || f.seqAt == 0 || f.baseAt == 0 || f.duration == 0 || f.duration > maxTicks || f.base > maxTicks {
		return f, errFragment
	}
	return f, nil
}

func runDuration(flags uint32, b []byte, deflt uint32) (uint64, error) {
	n := uint64(binary.BigEndian.Uint32(b))
	at := 4
	for _, optional := range []uint32{1, 4} { // data offset, flags of the first sample
		if flags&optional != 0 {
			at += 4
		}
	}
	entry := 0
	for _, field := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&field != 0 {
			entry += 4
		}
	}
	if flags&0x100 == 0 {
		return n * uint64(deflt), nil
	}
	if at > len(b) || n > uint64(len(b)-at)/uint64(entry) { //nolint:gosec // positive
		return 0, errFragment
	}
	var sum uint64
	for range n {
		sum += uint64(binary.BigEndian.Uint32(b[at:]))
		at += entry
	}
	return sum, nil
}

// patch gives a moof box, which f describes, another place in a film.
func (f fragment) patch(moof []byte, seq uint32, base uint64) {
	binary.BigEndian.PutUint32(moof[f.seqAt:], seq)
	if f.wide {
		binary.BigEndian.PutUint64(moof[f.baseAt:], base)
	} else {
		binary.BigEndian.PutUint32(moof[f.baseAt:], uint32(base)) //nolint:gosec // a span of hours
	}
}

func ticks(d time.Duration) uint64 { // of a whole number of milliseconds
	return uint64(max(d, 0)/time.Millisecond) * (TimeScale / 1000) //nolint:gosec // positive
}

func length(ticks uint64) time.Duration {
	return time.Duration(ticks/TimeScale)*time.Second + time.Duration(ticks%TimeScale)*time.Second/TimeScale //nolint:gosec // bounded in parseFragment
}
