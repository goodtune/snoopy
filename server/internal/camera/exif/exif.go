// Package exif puts a few standard Exif fields into a JPEG, so that any program
// that looks at photographs can tell when and where a picture of the screen was
// taken. It writes only what it is given; it does not read.
package exif

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"time"
)

// Info is what to say about a picture. Characters outside of ASCII, which Exif
// does not have in these fields, become question marks.
type Info struct {
	At          time.Time // written in UTC, with its offset
	Description string    // ImageDescription
	Software    string
	Host        string // HostComputer
	Comment     string // UserComment
}

// Types of a field.
const (
	typeASCII     = 2
	typeLong      = 4
	typeUndefined = 7
)

// Tags, from CIPA DC-008 (Exif 2.32).
const (
	tagImageDescription   = 0x010E
	tagSoftware           = 0x0131
	tagDateTime           = 0x0132
	tagHostComputer       = 0x013C
	tagExifIFD            = 0x8769
	tagExifVersion        = 0x9000
	tagDateTimeOriginal   = 0x9003
	tagDateTimeDigitized  = 0x9004
	tagOffsetTime         = 0x9010
	tagOffsetTimeOriginal = 0x9011
	tagOffsetDigitized    = 0x9012
	tagUserComment        = 0x9286
	tagSubSec             = 0x9290
	tagSubSecOriginal     = 0x9291
	tagSubSecDigitized    = 0x9292
)

type field struct {
	tag, kind uint16
	value     []byte
}

func text(tag uint16, s string) field { return field{tag, typeASCII, append([]byte(ascii(s)), 0)} }

func ascii(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return '?'
		}
		return r
	}, s)
}

var le = binary.LittleEndian

// directory encodes an image file directory that starts at offset start of the
// TIFF data, followed by the values that do not fit into it.
func directory(start int, fields []field) []byte {
	slices.SortFunc(fields, func(a, b field) int { return int(a.tag) - int(b.tag) })
	head := 2 + 12*len(fields) + 4
	b := le.AppendUint16(nil, uint16(len(fields))) //nolint:gosec // a few
	var values []byte
	for _, f := range fields {
		b = le.AppendUint16(b, f.tag)
		b = le.AppendUint16(b, f.kind)
		n := len(f.value)
		if f.kind == typeLong {
			n /= 4
		}
		b = le.AppendUint32(b, uint32(n)) //nolint:gosec // checked in Insert
		if len(f.value) <= 4 {
			b = append(b, append(slices.Clone(f.value), 0, 0, 0, 0)[:4]...)
			continue
		}
		b = le.AppendUint32(b, uint32(start+head+len(values))) //nolint:gosec // checked in Insert
		values = append(values, f.value...)
		if len(values)%2 != 0 {
			values = append(values, 0)
		}
	}
	return append(append(b, 0, 0, 0, 0), values...) // no further directory
}

// Insert returns a copy of the JPEG with the information added.
func Insert(jpeg []byte, i Info) ([]byte, error) {
	if len(jpeg) < 4 || jpeg[0] != 0xFF || jpeg[1] != 0xD8 {
		return nil, errors.New("not a JPEG")
	}
	at := i.At.UTC()
	date, ms, zone := at.Format("2006:01:02 15:04:05"), at.Format(".000")[1:], "+00:00"
	first := []field{
		text(tagImageDescription, i.Description), text(tagSoftware, i.Software),
		text(tagDateTime, date), text(tagHostComputer, i.Host),
		{tagExifIFD, typeLong, make([]byte, 4)},
	}
	const start = 8
	second := start + len(directory(start, first))
	for k := range first {
		if first[k].tag == tagExifIFD {
			le.PutUint32(first[k].value, uint32(second)) //nolint:gosec // checked below
		}
	}
	tiff := append([]byte("II*\x00\x08\x00\x00\x00"), directory(start, first)...)
	tiff = append(tiff, directory(second, []field{
		{tagExifVersion, typeUndefined, []byte("0232")},
		text(tagDateTimeOriginal, date), text(tagDateTimeDigitized, date),
		text(tagOffsetTime, zone), text(tagOffsetTimeOriginal, zone), text(tagOffsetDigitized, zone),
		text(tagSubSec, ms), text(tagSubSecOriginal, ms), text(tagSubSecDigitized, ms),
		{tagUserComment, typeUndefined, []byte("ASCII\x00\x00\x00" + ascii(i.Comment))},
	})...)
	segment := append([]byte("Exif\x00\x00"), tiff...)
	if len(segment)+2 > 0xFFFF {
		return nil, errors.New("too much information")
	}
	out := append(make([]byte, 0, len(jpeg)+len(segment)+4), 0xFF, 0xD8, 0xFF, 0xE1)
	out = binary.BigEndian.AppendUint16(out, uint16(len(segment)+2)) //nolint:gosec // checked above
	return append(append(out, segment...), jpeg[2:]...), nil
}
