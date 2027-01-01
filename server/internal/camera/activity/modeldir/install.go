package modeldir

import (
	"bufio"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"snoopy/internal/camera/activity"
)

// staging is a place next to a model directory where the new one is made.
// The camera never sees it half finished.
type staging struct {
	dir   string // where it will go
	root  string
	model string // becomes dir
	work  string // what is needed on the way
}

// abandoned is when a staging directory must be left over from a program
// that was killed.
const abandoned = 24 * time.Hour

func newStaging(dir string) (*staging, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return nil, fmt.Errorf("the model directory %q has to be an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	if err := replaceable(dir); err != nil {
		return nil, err
	}
	parent, prefix := filepath.Dir(dir), "."+filepath.Base(dir)+".new-"
	if err := makeParents(parent); err != nil {
		return nil, err
	}
	old, _ := filepath.Glob(filepath.Join(parent, prefix+"*"))
	for _, o := range old {
		if st, err := os.Lstat(o); err == nil && st.IsDir() && time.Since(st.ModTime()) > abandoned {
			_ = os.RemoveAll(o)
		}
	}
	root, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return nil, err
	}
	s := &staging{dir, root, filepath.Join(root, "model"), filepath.Join(root, "work")}
	if err := errors.Join(os.Mkdir(s.work, 0o700), os.Mkdir(s.model, 0o700), readable(s.model, 0o755)); err != nil {
		s.remove()
		return nil, err
	}
	return s, nil
}

func (s *staging) remove() { _ = os.RemoveAll(s.root) }

// replaceable makes sure that what is replaced is a model directory, so that
// a wrong path does not cost anyone's files.
func replaceable(dir string) error {
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, activity.ManifestName)); err != nil && len(entries) > 0 {
		return fmt.Errorf("%s has files in it but is not a model directory; not touching it", dir)
	}
	return nil
}

// makeParents creates directories that everyone can look into, whatever the
// umask is. Existing ones stay as they are.
func makeParents(dir string) error {
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := makeParents(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // not secret
		return err
	}
	return readable(dir, 0o755)
}

func readable(path string, mode os.FileMode) error { return os.Chmod(path, mode) }

// install moves the finished model directory into place. If there is one, the
// two are swapped in one step, so that there is always a complete one.
func (s *staging) install() error {
	if err := errors.Join(syncDir(s.model), replaceable(s.dir)); err != nil {
		return err
	}
	err := unix.Renameat2(unix.AT_FDCWD, s.model, unix.AT_FDCWD, s.dir, unix.RENAME_EXCHANGE)
	switch {
	case errors.Is(err, unix.ENOENT): // the first one
		err = os.Rename(s.model, s.dir)
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS): // not on this file system
		err = s.replace()
	}
	if err != nil {
		return fmt.Errorf("installing the model: %w", err)
	}
	return syncDir(filepath.Dir(s.dir))
}

// replace is install for file systems that cannot swap. If the second step
// fails, the old directory comes back.
func (s *staging) replace() error {
	old := filepath.Join(s.root, "old")
	if err := os.Rename(s.dir, old); err != nil {
		return err
	}
	if err := os.Rename(s.model, s.dir); err != nil {
		return errors.Join(err, os.Rename(old, s.dir))
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // ours
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func writeFile(path string, b []byte) error {
	return create(path, func(w io.Writer) error { _, err := w.Write(b); return err })
}

// create writes a file that everyone can read, and waits until it is stored.
func create(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // in our staging directory
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	if err = write(w); err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = errors.Join(f.Chmod(0o644), f.Sync())
	}
	return errors.Join(err, f.Close())
}

// Check verifies an installed model directory: that it is complete, goes with
// this version, and can be read but not changed by the camera.
func Check(dir string) (*activity.Model, error) {
	m, err := activity.LoadModel(dir)
	if err != nil {
		return nil, err
	}
	names := []string{".", activity.ManifestName, m.Encoder}
	if m.Source == activity.Fetched {
		names = append(names, licenseName)
	}
	var wrong []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		want := os.FileMode(0o444)
		if st.IsDir() {
			want = 0o555
		}
		if mode := st.Mode().Perm(); mode&want != want || mode&0o022 != 0 {
			wrong = append(wrong, fmt.Sprintf("%s (%v)", p, mode))
		}
	}
	if wrong != nil {
		return nil, fmt.Errorf("everyone has to be able to read these, and only the owner to change them: %s", strings.Join(wrong, ", "))
	}
	return m, nil
}

// testPicture is grey with a few lines.
func testPicture() image.Image {
	m := image.NewGray(image.Rect(0, 0, 640, 360))
	for i := range m.Pix {
		m.Pix[i] = uint8(60 + i/640%120)
	}
	for x := 100; x < 500; x++ {
		m.SetGray(x, 100, color.Gray{255})
	}
	return m
}
