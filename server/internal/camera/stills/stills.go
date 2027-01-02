// Package stills keeps the pictures of the screen that were classified, as
// JPEG files, so that they can be looked at, or classified again, later. What
// the classification was is not kept.
//
// The files are in one directory for each day, called after the time in UTC,
// so that their order is that of time and no hour happens twice:
//
//	2027-03-05/16-02-11.250Z_alex.jpg
package stills

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"snoopy/internal/camera/clip"
	"snoopy/internal/camera/exif"
)

const (
	dayLayout  = "2006-01-02"
	timeLayout = "15-04-05.000Z"
	ext        = ".jpg"
	// unfinished is the name of the file being written. There is one writer.
	unfinished = "unfinished.tmp"

	tidyEvery = time.Minute
	// maxPicture bounds what is read, and maxWaiting the pictures that wait for
	// the disk: an uncompressed one is 3 MB.
	maxPicture = 32 << 20
	maxWaiting = 4
)

// Picture is one to keep.
type Picture struct {
	At   time.Time
	User string
	// JPEG returns the picture. It is called in the background.
	JPEG func() ([]byte, error)
}

// Reason is why a picture was deleted, or not kept.
type Reason string

// Reasons.
const (
	Slow  Reason = "slow"  // the disk does not keep up
	Full  Reason = "full"  // the disk is nearly full and there is nothing older to delete
	Error Reason = "error" // it could not be written
	Age   Reason = "age"   // deleted: older than the limit
	Space Reason = "space" // deleted: to make room
)

// Options are a Keeper's settings and dependencies.
type Options struct {
	Dir  string
	Keep time.Duration // older pictures are deleted; 0 keeps them
	Free uint64        // bytes to leave free on the disk
	// FreeBytes returns the free space in a directory.
	FreeBytes func(dir string) (uint64, error)
	// OldestVideo returns the age of the oldest saved video. On a full disk the
	// pictures from before it go first, and the later ones are left to it.
	OldestVideo func() (time.Time, bool)

	Software, Host, Comment string // for Exif; the user is added to Comment

	// What happened.
	Saved   func(bytes int)
	Dropped func(Reason)
	Deleted func(Reason)
	// Log is called when saving begins to fail (with the reason) and when it
	// works again (nil).
	Log func(error)
}

// Keeper writes pictures to the disk and deletes old ones.
type Keeper struct {
	Options
	queue  chan Picture
	failed string // what Log was told last
	full   bool
}

// New returns a Keeper. Its directory is made if need be, for its owner only.
func New(o Options) (*Keeper, error) {
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	return &Keeper{Options: o, queue: make(chan Picture, maxWaiting)}, nil
}

// Add hands over a picture. It never waits.
func (k *Keeper) Add(p Picture) {
	select {
	case k.queue <- p:
	default:
		k.Dropped(Slow)
	}
}

// Run saves pictures until ctx is done.
func (k *Keeper) Run(ctx context.Context) {
	t := time.NewTicker(tidyEvery)
	defer t.Stop()
	k.tidy(time.Now())
	for {
		select {
		case <-ctx.Done():
			for len(k.queue) > 0 {
				k.save(<-k.queue)
			}
			return
		case p := <-k.queue:
			k.save(p)
		case now := <-t.C:
			k.tidy(now)
		}
	}
}

func (k *Keeper) save(p Picture) {
	if k.full {
		k.Dropped(Full)
		return
	}
	n, err := k.write(p)
	if err != nil {
		k.Dropped(Error)
		k.report(err)
		return
	}
	k.Saved(n)
	k.report(nil)
}

// report tells Log about each new kind of trouble once.
func (k *Keeper) report(err error) {
	now := ""
	if err != nil {
		now = "failed"
		if k.full {
			now = "full"
		}
	}
	if now != k.failed {
		k.failed = now
		k.Log(err)
	}
}

func (k *Keeper) write(p Picture) (int, error) {
	b, err := p.JPEG()
	if err != nil {
		return 0, err
	}
	at, user := p.At.UTC(), clip.User(p.User)
	b, err = exif.Insert(b, exif.Info{
		At: at, Software: k.Software, Host: k.Host,
		Description: "Screen of " + user, Comment: strings.TrimSpace("user=" + user + " " + k.Comment),
	})
	if err != nil {
		return 0, err
	}
	day := filepath.Join(k.Dir, at.Format(dayLayout))
	if err := os.MkdirAll(day, 0o700); err != nil {
		return 0, err
	}
	// Under another name first, so that nobody sees half a picture.
	tmp := filepath.Join(k.Dir, unfinished)
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return len(b), os.Rename(tmp, filepath.Join(day, at.Format(timeLayout)+"_"+user+ext))
}

// tidy deletes pictures that are too old and, oldest first, as many as it
// takes to leave enough of the disk free.
func (k *Keeper) tidy(now time.Time) {
	oldestVideo := sync.OnceValues(k.OldestVideo)
	days, err := days(k.Dir)
	if err != nil {
		k.report(err)
		return
	}
	for _, day := range days {
		files, err := pictures(k.Dir, day)
		if err != nil {
			k.report(err)
			return
		}
		done := false
		for _, f := range files {
			why := Age
			if k.Keep == 0 || now.Sub(f.At) <= k.Keep {
				if why = Space; !k.low() {
					done = true
					break
				}
				if at, have := oldestVideo(); have && !f.At.Before(at) {
					done = true // the video makes room
					break
				}
			}
			if err := os.Remove(filepath.Join(k.Dir, f.path())); err != nil {
				k.report(err)
				return
			}
			k.Deleted(why)
		}
		if done {
			k.setFull(false)
			return
		}
		if day != now.UTC().Format(dayLayout) {
			_ = os.Remove(filepath.Join(k.Dir, day)) // fails if it is not empty
		}
	}
	// Nothing is left to delete here.
	full := k.low()
	if full {
		_, have := oldestVideo()
		full = !have
	}
	k.setFull(full)
}

func (k *Keeper) low() bool {
	n, err := k.FreeBytes(k.Dir)
	return err == nil && n < k.Free
}

func (k *Keeper) setFull(full bool) {
	if full == k.full {
		return
	}
	if k.full = full; full {
		k.report(errors.New("the disk is nearly full and there is nothing older to delete"))
	} else {
		k.report(nil)
	}
}

// Still is a picture that was kept.
type Still struct {
	At    time.Time // to the millisecond, UTC
	User  string
	Bytes int64
}

// ID names the picture.
func (s Still) ID() string { return s.At.Format("20060102T150405.000Z") + "_" + s.User }

func (s Still) path() string {
	return filepath.Join(s.At.Format(dayLayout), s.At.Format(timeLayout)+"_"+s.User+ext)
}

// days lists the directories with pictures, oldest first.
func days(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries { // sorted
		if _, err := time.Parse(dayLayout, e.Name()); err == nil && e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, err
}

// pictures lists those of a day, oldest first, without their sizes.
func pictures(dir, day string) ([]Still, error) {
	entries, err := os.ReadDir(filepath.Join(dir, day))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []Still
	for _, e := range entries {
		name, isJPEG := strings.CutSuffix(e.Name(), ext)
		if len(name) < len(timeLayout)+2 || !isJPEG || !e.Type().IsRegular() || name[len(timeLayout)] != '_' {
			continue
		}
		at, err := time.Parse(dayLayout+" "+timeLayout, day+" "+name[:len(timeLayout)])
		user := name[len(timeLayout)+1:]
		if s := (Still{At: at, User: user}); err == nil && user == clip.User(user) && s.path() == filepath.Join(day, e.Name()) {
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(a, b Still) int { return a.At.Compare(b.At) })
	return out, err
}

// Library reads the pictures in a directory. It is safe for concurrent use.
type Library struct{ Dir string }

// List returns the pictures from a span, oldest first, at most limit of them,
// and the time of the one after that, if there is one.
func (l Library) List(ctx context.Context, from, to time.Time, user string, limit int) (list []Still, next time.Time, err error) {
	days, err := days(l.Dir)
	if err != nil {
		return nil, next, err
	}
	first, last := from.UTC().Format(dayLayout), to.UTC().Format(dayLayout)
	for _, day := range days {
		if day < first || day > last {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, next, err
		}
		all, err := pictures(l.Dir, day)
		if err != nil {
			return nil, next, err
		}
		for _, s := range all {
			if s.At.Before(from) || !s.At.Before(to) || user != "" && s.User != clip.User(user) {
				continue
			}
			if len(list) == limit {
				return list, s.At, nil
			}
			fi, err := os.Lstat(filepath.Join(l.Dir, s.path()))
			if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
				continue // just deleted, or cut short by a power failure
			}
			s.Bytes = fi.Size()
			list = append(list, s)
		}
	}
	return list, next, nil
}

// ErrNothing means that there is no such picture.
var ErrNothing = errors.New("there is no picture from then")

// At returns the newest picture that is not after at, and not older than
// within.
func (l Library) At(ctx context.Context, at time.Time, user string, within time.Duration) (Still, []byte, error) {
	days, err := days(l.Dir)
	if err != nil {
		return Still{}, nil, err
	}
	from := at.Add(-within)
	first, last := from.UTC().Format(dayLayout), at.UTC().Format(dayLayout)
	for _, day := range slices.Backward(days) {
		if day < first || day > last {
			continue
		}
		if err := ctx.Err(); err != nil {
			return Still{}, nil, err
		}
		all, err := pictures(l.Dir, day)
		if err != nil {
			return Still{}, nil, err
		}
		for _, s := range slices.Backward(all) {
			if s.At.After(at) || user != "" && s.User != clip.User(user) {
				continue
			}
			if s.At.Before(from) {
				return Still{}, nil, ErrNothing
			}
			b, err := l.read(s)
			if err != nil || len(b) == 0 {
				continue
			}
			s.Bytes = int64(len(b))
			return s, b, nil
		}
	}
	return Still{}, nil, ErrNothing
}

func (l Library) read(s Still) ([]byte, error) {
	root, err := os.OpenRoot(l.Dir) // no link leads out of it
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat(s.path())
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxPicture {
		return nil, fmt.Errorf("%s is not a picture", s.ID())
	}
	return root.ReadFile(s.path())
}
