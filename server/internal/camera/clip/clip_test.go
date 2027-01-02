package clip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

var (
	sps = []byte{
		0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04,
		0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20,
	}
	pps  = []byte{0x08, 0x06, 0x07, 0x08}
	pps2 = []byte{0x08, 0x06, 0x07, 0x09}
)

// film writes files as the camera does: two pictures a second, a keyframe
// every two seconds.
type film struct {
	t   *testing.T
	dir string
	old bool // as before there were Reference boxes
}

func (f film) write(name string, at time.Time, groups int, pps []byte) {
	f.t.Helper()
	b, err := Init(sps, pps, at)
	if err != nil {
		f.t.Fatal(err)
	}
	for i := range groups {
		base := uint64(i) * 2 * TimeScale //nolint:gosec // small
		if !f.old {
			b = append(b, Reference(at.Add(time.Duration(i)*2*time.Second), base)...)
		}
		var samples []*fmp4.Sample
		for k := range 4 {
			samples = append(samples, &fmp4.Sample{Duration: TimeScale / 2, IsNonSyncSample: k > 0, Payload: []byte(name + string(rune('a'+i)))})
		}
		var p seekablebuffer.Buffer
		if err := (fmp4.Part{SequenceNumber: uint32(i + 1), Tracks: []*fmp4.PartTrack{{ID: TrackID, BaseTime: base, Samples: samples}}}).Marshal(&p); err != nil { //nolint:gosec // small
			f.t.Fatal(err)
		}
		b = append(b, p.Bytes()...)
	}
	path := filepath.Join(f.dir, name+Ext)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		f.t.Fatal(err)
	}
	end := at.Add(time.Duration(groups) * 2 * time.Second)
	if err := os.Chtimes(path, end, end); err != nil {
		f.t.Fatal(err)
	}
}

func library(dir string, zone *time.Location) *Library {
	l := NewLibrary(dir)
	l.zone = func() *time.Location { return zone }
	return l
}

func day(h, m, s int) time.Time { return time.Date(2027, 3, 5, h, m, s, 0, time.UTC) }

func TestHeaderHasTheTime(t *testing.T) {
	at := time.Date(2027, 3, 5, 16, 0, 0, 0, time.FixedZone("", 3600))
	b, err := Init(sps, pps, at)
	if err != nil {
		t.Fatal(err)
	}
	want := binary.BigEndian.AppendUint32(nil, uint32(at.Unix()+secondsTo1970)) //nolint:gosec // test
	if n := bytes.Count(b, append(want, want...)); n != 3 {                     // creation and modification, in three boxes
		t.Errorf("%d headers have the time, want 3", n)
	}
}

func TestReference(t *testing.T) {
	for _, at := range []time.Time{
		time.Date(2027, 3, 5, 16, 0, 0, 123e6, time.UTC), time.Date(2027, 3, 5, 16, 0, 0, 999999999, time.UTC),
		time.Date(2040, 1, 1, 0, 0, 0, 1e6, time.UTC), // NTP's next era
	} {
		got, media, ok := reference(Reference(at, 1<<40)[8:])
		if !ok || media != 1<<40 || got.Sub(at).Abs() > 500*time.Microsecond || got.Nanosecond()%1e6 != 0 {
			t.Errorf("%v: %v %d %v", at, got, media, ok)
		}
	}
}

func TestNames(t *testing.T) {
	for _, c := range []struct{ name, others, user string }{
		{"2027-03-05_16-00-00_alex.mp4", "", "alex"},
		{"2027-03-05_16-00-00_alex~2.mp4", "", "alex"},
		{"2027-03-05_16-00-00_alex_2.mp4", "", "alex_2"},
		{"2027-03-05_16-00-00_alex_2.mp4", "2027-03-05_16-00-00_alex.mp4", "alex"},
		{"2027-03-05_16-00-00_.mp4", "", ""},
		{"2027-13-05_16-00-00_alex.mp4", "", ""},
		{"2027-03-05_16-00-00_al ex.mp4", "", ""},
		{"notes.mp4", "", ""},
		{"2027-03-05_16-00-00_alex.txt", "", ""},
	} {
		_, user, ok := parseName(c.name, func(s string) bool { return s == c.others })
		if user = map[bool]string{true: user}[ok]; user != c.user {
			t.Errorf("%s (next to %q): %q, want %q", c.name, c.others, user, c.user)
		}
	}
}

// TestClocksGoBack: 2026-11-01 has 01:30 twice in New York.
func TestClocksGoBack(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	for _, old := range []bool{true, false} {
		dir := t.TempDir()
		f := film{t, dir, old}
		for _, at := range []time.Time{first, first.Add(time.Hour)} {
			name := Base(at.In(zone), "alex")
			if at != first {
				name = Numbered(name, 2)
			}
			f.write(name, at, 3, pps)
		}
		list, err := library(dir, zone).Segments(t.Context(), first.Add(-time.Hour), first.Add(3*time.Hour), "alex")
		if err != nil || len(list) != 2 || !list[0].Start.Equal(first) || !list[1].Start.Equal(first.Add(time.Hour)) || !list[1].End.Equal(first.Add(time.Hour+6*time.Second)) {
			t.Errorf("old %v: %+v, %v", old, list, err)
		}
	}
	// In the hour that is left out in spring there is nothing to confuse.
	spring := time.Date(2027, 3, 14, 7, 0, 0, 0, time.UTC)
	if got := nameStart(spring.In(zone).Format(nameTime), zone, time.Minute, spring.Add(time.Minute)); !got.Equal(spring) {
		t.Errorf("spring: %v", got)
	}
}

func TestSegments(t *testing.T) {
	dir := t.TempDir()
	f := film{t: t, dir: dir}
	f.write("2027-03-05_16-00-00_alex", day(16, 0, 0), 5, pps)
	f.write("2027-03-05_17-00-00_sam", day(17, 0, 0), 5, pps)
	for name, text := range map[string]string{"2027-03-05_16-30-00_alex.mp4": "not a video", "2027-03-05_16-31-00_alex.mp4": "", "notes.txt": "x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "secret.mp4")
	if err := os.Rename(filepath.Join(dir, "2027-03-05_17-00-00_sam.mp4"), outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "2027-03-05_17-00-00_sam.mp4")); err != nil {
		t.Fatal(err)
	}
	l := library(dir, time.UTC)
	for range 2 { // the second time from memory
		list, err := l.Segments(t.Context(), day(0, 0, 0), day(23, 0, 0), "")
		if err != nil || len(list) != 1 || list[0].ID != "2027-03-05_16-00-00_alex" || list[0].User != "alex" ||
			!list[0].Start.Equal(day(16, 0, 0)) || !list[0].End.Equal(day(16, 0, 10)) || list[0].Bytes == 0 {
			t.Fatalf("%+v, %v", list, err)
		}
	}
	for _, c := range []struct {
		from, to time.Time
		user     string
		want     int
	}{
		{day(16, 0, 9), day(16, 0, 11), "", 1}, {day(16, 0, 10), day(16, 0, 11), "", 0}, // half-open
		{day(15, 0, 0), day(16, 0, 0), "", 0}, {day(15, 0, 0), day(16, 0, 1), "alex", 1}, {day(15, 0, 0), day(16, 0, 1), "sam", 0},
	} {
		if list, _ := l.Segments(t.Context(), c.from, c.to, c.user); len(list) != c.want {
			t.Errorf("%v: %+v", c, list)
		}
	}
	if list, err := library(filepath.Join(dir, "none"), time.UTC).Segments(t.Context(), day(0, 0, 0), day(23, 0, 0), ""); err != nil || len(list) != 0 {
		t.Errorf("no directory: %v, %v", list, err)
	}
}

// parsed is what a player finds in a cut.
func parsed(t *testing.T, c *Cut) (bases []uint64, payloads string) {
	t.Helper()
	var b bytes.Buffer
	n, err := c.WriteTo(&b)
	if err != nil || n != c.Bytes || int64(b.Len()) != n {
		t.Fatalf("%d of %d bytes, %v", n, c.Bytes, err)
	}
	var parts fmp4.Parts
	if err := parts.Unmarshal(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	for i, p := range parts {
		if p.SequenceNumber != uint32(i+1) { //nolint:gosec // small
			t.Errorf("part %d is number %d", i, p.SequenceNumber)
		}
		bases = append(bases, p.Tracks[0].BaseTime/TimeScale)
		s := string(p.Tracks[0].Samples[0].Payload)
		payloads += s[len(s)-1:]
	}
	for box := range boxes(b.Bytes()) {
		if box.kind == "prft" {
			at, media, ok := reference(box.body)
			if !ok || !at.Equal(c.Start.Add(length(media))) {
				t.Errorf("reference %v at %d", at, media)
			}
		}
	}
	return bases, payloads
}

func TestCut(t *testing.T) {
	dir := t.TempDir()
	f := film{t: t, dir: dir}
	f.write("2027-03-05_16-00-00_alex", day(16, 0, 0), 5, pps)  // a-e, to :10
	f.write("2027-03-05_16-00-10_alex", day(16, 0, 10), 5, pps) // a-e, to :20
	f.write("2027-03-05_16-00-23_alex", day(16, 0, 23), 2, pps) // after a short hole, to :27
	f.write("2027-03-05_16-01-00_alex", day(16, 1, 0), 2, pps)  // after a long one
	f.write("2027-03-05_16-01-04_sam", day(16, 1, 4), 2, pps)
	f.write("2027-03-05_16-01-08_sam", day(16, 1, 8), 2, pps2)
	l := library(dir, time.UTC)
	for _, c := range []struct {
		name             string
		from, to         time.Time
		user             string
		start, end, next time.Time
		bases            []uint64
		payloads         string
	}{
		{"starts at the keyframe before", day(16, 0, 3), day(16, 0, 5), "", day(16, 0, 2), day(16, 0, 6), time.Time{}, []uint64{0, 2}, "bc"},
		{"ends before to", day(16, 0, 2), day(16, 0, 4), "", day(16, 0, 2), day(16, 0, 4), time.Time{}, []uint64{0}, "b"},
		{"across files", day(16, 0, 8), day(16, 0, 13), "alex", day(16, 0, 8), day(16, 0, 14), time.Time{}, []uint64{0, 2, 4}, "eab"},
		{"across a short hole", day(16, 0, 18), day(16, 0, 30), "", day(16, 0, 18), day(16, 0, 27), time.Time{}, []uint64{0, 5, 7}, "eab"},
		{"up to a long hole", day(16, 0, 25), day(16, 2, 0), "", day(16, 0, 25), day(16, 0, 27), day(16, 1, 0), []uint64{0}, "b"},
		{"from within a hole", day(16, 0, 40), day(16, 1, 1), "", day(16, 1, 0), day(16, 1, 2), time.Time{}, []uint64{0}, "a"},
		{"up to another user", day(16, 1, 2), day(16, 2, 0), "", day(16, 1, 2), day(16, 1, 4), day(16, 1, 4), []uint64{0}, "b"},
		{"up to another picture size", day(16, 1, 4), day(16, 2, 0), "sam", day(16, 1, 4), day(16, 1, 8), day(16, 1, 8), []uint64{0, 2}, "ab"},
	} {
		got, err := l.Cut(t.Context(), c.from, c.to, c.user)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		bases, payloads := parsed(t, got)
		if !got.Start.Equal(c.start) || !got.End.Equal(c.end) || !got.Next.Equal(c.next) || payloads != c.payloads || len(bases) != len(c.bases) {
			t.Errorf("%s: %v to %v, next %v, %v %q", c.name, got.Start, got.End, got.Next, bases, payloads)
			continue
		}
		for i := range bases {
			if bases[i] != c.bases[i] {
				t.Errorf("%s: starts %v, want %v", c.name, bases, c.bases)
			}
		}
	}
	if _, err := l.Cut(t.Context(), day(16, 0, 30), day(16, 0, 50), ""); !errors.Is(err, ErrNothing) {
		t.Errorf("in a hole: %v", err)
	}
	// Following Next shows everything once and comes to an end.
	all, from := "", day(0, 0, 0)
	for i := 0; ; i++ {
		c, err := l.Cut(t.Context(), from, day(23, 0, 0), "")
		if err != nil || i > 10 {
			t.Fatal(i, err)
		}
		_, p := parsed(t, c)
		all += p
		if c.Next.IsZero() {
			break
		}
		from = c.Next
	}
	if all != "abcdeabcde"+"ab"+"ab"+"ab"+"ab" {
		t.Errorf("all in all %q", all)
	}
}

func TestCutOldFiles(t *testing.T) {
	dir := t.TempDir()
	f := film{t, dir, true}
	f.write("2027-03-05_16-00-00_alex", day(16, 0, 0), 5, pps)
	f.write("2027-03-05_16-00-10_alex", day(16, 0, 10), 5, pps)
	c, err := library(dir, time.UTC).Cut(t.Context(), day(16, 0, 9), day(16, 0, 11), "")
	if err != nil || !c.Start.Equal(day(16, 0, 8)) || !c.End.Equal(day(16, 0, 12)) {
		t.Fatalf("%+v, %v", c, err)
	}
	parsed(t, c)
}

// TestUnfinishedFile: the camera is writing it, or the power failed.
func TestUnfinishedFile(t *testing.T) {
	dir := t.TempDir()
	film{t: t, dir: dir}.write("2027-03-05_16-00-00_alex", day(16, 0, 0), 3, pps)
	path := filepath.Join(dir, "2027-03-05_16-00-00_alex.mp4")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	last := time.Time{}
	for n := range len(whole) + 1 {
		if err := os.WriteFile(path, whole[:n], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, day(16, 0, 6), day(16, 0, 6)); err != nil {
			t.Fatal(err)
		}
		list, err := library(dir, time.UTC).Segments(t.Context(), day(15, 0, 0), day(17, 0, 0), "")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 1 {
			if list[0].End.Before(last) {
				t.Fatalf("%d bytes: ends at %v", n, list[0].End)
			}
			last = list[0].End
		}
	}
	if !last.Equal(day(16, 0, 6)) {
		t.Errorf("ends at %v", last)
	}
	c, err := library(dir, time.UTC).Cut(t.Context(), day(16, 0, 0), day(16, 1, 0), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, int64(len(whole)/2)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteTo(&bytes.Buffer{}); !errors.Is(err, ErrChanged) {
		t.Errorf("cut short: %v", err)
	}
}

// FuzzFragment: files are ours, but a disk can be wrong.
func FuzzFragment(f *testing.F) {
	var p seekablebuffer.Buffer
	if err := (fmp4.Part{Tracks: []*fmp4.PartTrack{{ID: 1, Samples: []*fmp4.Sample{{Duration: 9, Payload: []byte("x")}}}}}).Marshal(&p); err != nil {
		f.Fatal(err)
	}
	f.Add(p.Bytes())
	f.Add([]byte(strings.Repeat("\x00\x00\x00\x10moof", 4)))
	f.Fuzz(func(_ *testing.T, b []byte) {
		if len(b) >= 8 {
			if fr, err := parseFragment(b); err == nil {
				fr.patch(b, 1, 2)
			}
		}
	})
}
