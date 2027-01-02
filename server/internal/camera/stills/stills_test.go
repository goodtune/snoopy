package stills

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func picture(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// kept is a Keeper, and what it reported.
type kept struct {
	*Keeper
	saved            int
	dropped, deleted map[Reason]int
	logged           []error
	free             uint64
	video            time.Time
}

func keeper(t *testing.T) *kept {
	k := &kept{dropped: map[Reason]int{}, deleted: map[Reason]int{}, free: 100}
	var err error
	k.Keeper, err = New(Options{
		Dir: filepath.Join(t.TempDir(), "frames"), Keep: 30 * 24 * time.Hour, Free: 10,
		FreeBytes:   func(string) (uint64, error) { return k.free, nil },
		OldestVideo: func() (time.Time, bool) { return k.video, !k.video.IsZero() },
		Saved:       func(int) { k.saved++ }, Dropped: func(r Reason) { k.dropped[r]++ }, Deleted: func(r Reason) { k.deleted[r]++ },
		Log: func(err error) { k.logged = append(k.logged, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (k *kept) at(t *testing.T, at time.Time, user string) {
	t.Helper()
	b := picture(t)
	k.save(Picture{At: at, User: user, JPEG: func() ([]byte, error) { return b, nil }})
}

var noon = time.Date(2027, 3, 5, 12, 0, 0, 0, time.UTC)

func TestKeepAndFind(t *testing.T) {
	k := keeper(t)
	// Across midnight UTC, from a time zone where it is another day.
	east := time.FixedZone("", 10*3600)
	first := time.Date(2027, 3, 6, 9, 59, 59, 250e6, east)
	k.at(t, first, "alex")
	k.at(t, first.Add(2*time.Second), "sam/../x")
	k.at(t, first.Add(4*time.Second), "alex")
	if k.saved != 3 || len(k.logged) != 0 {
		t.Fatalf("saved %d, %v", k.saved, k.logged)
	}
	for _, name := range []string{"2027-03-05/23-59-59.250Z_alex.jpg", "2027-03-06/00-00-01.250Z_sam-..-x.jpg"} {
		if fi, err := os.Stat(filepath.Join(k.Dir, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", name, fi, err)
		}
	}
	for _, d := range []string{"", "2027-03-05"} {
		if fi, err := os.Stat(filepath.Join(k.Dir, d)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("directory %q: %v, %v", d, fi, err)
		}
	}
	l := Library{k.Dir}
	list, next, err := l.List(t.Context(), first, first.Add(time.Hour), "", 2)
	if err != nil || len(list) != 2 || !list[0].At.Equal(first) || list[1].User != "sam-..-x" || list[0].Bytes == 0 || !next.Equal(first.Add(4*time.Second)) {
		t.Errorf("list %+v, next %v, %v", list, next, err)
	}
	list, next, err = l.List(t.Context(), first.Add(time.Millisecond), first.Add(time.Hour), "alex", 2)
	if err != nil || len(list) != 1 || !next.IsZero() {
		t.Errorf("alex: %+v, next %v, %v", list, next, err)
	}
	for _, c := range []struct {
		at     time.Time
		user   string
		within time.Duration
		want   time.Time
	}{
		{first, "", time.Minute, first},
		{first.Add(3 * time.Second), "", time.Minute, first.Add(2 * time.Second)},
		{first.Add(3 * time.Second), "alex", time.Minute, first},
		{first.Add(3 * time.Second), "alex", time.Second, time.Time{}},
		{first.Add(-time.Second), "", time.Hour, time.Time{}},
	} {
		s, b, err := l.At(t.Context(), c.at, c.user, c.within)
		if c.want.IsZero() {
			if !errors.Is(err, ErrNothing) {
				t.Errorf("%+v: %v, %v", c, s, err)
			}
		} else if err != nil || !s.At.Equal(c.want) || len(b) == 0 {
			t.Errorf("%+v: %v, %v", c, s, err)
		}
	}
}

func TestStrayFiles(t *testing.T) {
	k := keeper(t)
	k.at(t, noon, "alex")
	day := filepath.Join(k.Dir, "2027-03-05")
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(
		os.Symlink(outside, filepath.Join(day, "12-00-01.000Z_alex.jpg")),
		os.WriteFile(filepath.Join(day, "12-00-02.000Z_alex.jpg"), nil, 0o600), // the power failed
		os.WriteFile(filepath.Join(day, "12-00-03.000Z_al ex.jpg"), []byte("x"), 0o600),
		os.WriteFile(filepath.Join(day, "notes.txt"), []byte("x"), 0o600),
		os.Symlink("/", filepath.Join(k.Dir, "2027-03-04")),
	); err != nil {
		t.Fatal(err)
	}
	if s, _, err := (Library{k.Dir}).At(t.Context(), noon.Add(time.Minute), "", time.Hour); err != nil || !s.At.Equal(noon) {
		t.Errorf("%v, %v", s, err)
	}
	if l, _, err := (Library{k.Dir}).List(t.Context(), noon, noon.Add(time.Hour), "", 10); err != nil || len(l) != 1 {
		t.Errorf("%v, %v", l, err)
	}
	if l, _, err := (Library{filepath.Join(k.Dir, "none")}).List(t.Context(), noon, noon.Add(time.Hour), "", 10); err != nil || len(l) != 0 {
		t.Errorf("no directory: %v, %v", l, err)
	}
}

func (k *kept) count(t *testing.T) int {
	t.Helper()
	l, _, err := Library{k.Dir}.List(t.Context(), noon.AddDate(-1, 0, 0), noon.AddDate(1, 0, 0), "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(l)
}

func TestTidy(t *testing.T) {
	k := keeper(t)
	for d := range 40 {
		k.at(t, noon.AddDate(0, 0, -d), "alex")
	}
	k.tidy(noon)
	if k.deleted[Age] != 9 || k.count(t) != 31 {
		t.Errorf("deleted %v, %d left", k.deleted, k.count(t))
	}
	if days, _ := days(k.Dir); len(days) != 31 {
		t.Errorf("%d directories left", len(days))
	}

	// Too little room: what is older than the video goes, until there is enough.
	k.free, k.video = 5, noon.AddDate(0, 0, -20)
	k.FreeBytes = func(string) (uint64, error) { return k.free + uint64(k.deleted[Space]), nil } //nolint:gosec // small
	k.tidy(noon)
	if k.deleted[Space] != 5 || k.full {
		t.Errorf("deleted %v, full %v", k.deleted, k.full)
	}
	k.free = 0
	k.Free = 1000
	k.tidy(noon)
	if k.deleted[Space] != 10 || k.full { // 30 to 21 days old; the video makes room
		t.Errorf("deleted %v, full %v", k.deleted, k.full)
	}
	// Without video all go, and then nothing is saved, which is said once.
	k.video = time.Time{}
	k.tidy(noon)
	k.tidy(noon)
	k.at(t, noon, "alex")
	k.at(t, noon, "alex")
	if k.count(t) != 0 || k.dropped[Full] != 2 || len(k.logged) != 1 || k.logged[0] == nil {
		t.Errorf("%d left, dropped %v, logged %v", k.count(t), k.dropped, k.logged)
	}
	k.Free = 0
	k.tidy(noon)
	k.at(t, noon, "alex")
	if k.count(t) != 1 || len(k.logged) != 2 || k.logged[1] != nil {
		t.Errorf("room again: %d, logged %v", k.count(t), k.logged)
	}
}

func TestTrouble(t *testing.T) {
	k := keeper(t)
	if err := os.RemoveAll(k.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(k.Dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	k.at(t, noon, "alex")
	k.at(t, noon, "alex")
	if k.dropped[Error] != 2 || len(k.logged) != 1 {
		t.Errorf("dropped %v, logged %v", k.dropped, k.logged)
	}
}

// TestNeverWaits: a picture for a busy disk is dropped and counted.
func TestNeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := keeper(t)
		ctx, cancel := context.WithCancel(t.Context())
		release, b := make(chan struct{}), picture(t)
		done := make(chan struct{})
		go func() { defer close(done); k.Run(ctx) }()
		for i := range 10 {
			k.Add(Picture{At: noon.Add(time.Duration(i) * time.Second), User: "alex", JPEG: func() ([]byte, error) { <-release; return b, nil }})
			synctest.Wait()
		}
		if k.dropped[Slow] != 10-1-maxWaiting {
			t.Errorf("dropped %v", k.dropped)
		}
		cancel()
		close(release)
		<-done
		if k.saved != 1+maxWaiting { // what waits is saved at the end
			t.Errorf("saved %d", k.saved)
		}
	})
}
