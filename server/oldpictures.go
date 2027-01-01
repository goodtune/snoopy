package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/google/uuid"
)

// oldPicturesDir is where the recorder kept the pictures for its web page
// until 0.7.0. It could not be configured and did not follow XDG_CACHE_HOME.
func oldPicturesDir(home string) string {
	return filepath.Join(home, ".cache", "snoopy", "images")
}

// isOldPicture reports whether name is one that the recorder gave its
// pictures: a random UUID, or the placeholder from before the first one.
func isOldPicture(name string) bool {
	id, ok := strings.CutSuffix(name, ".jpg")
	return ok && (id == "waiting" || len(id) == 36 && uuid.Validate(id) == nil)
}

// removeOldPictures deletes the pictures that earlier versions left in dir,
// and dir itself once it is empty, unless it is keep, where recordings go.
// Anything else in it stays. Failing is not worth more than a line in the log.
func removeOldPictures(ctx context.Context, dir, keep string, log *slog.Logger) {
	n, size, err := deleteOldPictures(ctx, dir, keep)
	if n > 0 {
		log.Info(fmt.Sprintf("Removed %d old live-view pictures (%.1f MB) from %s", n, float64(size)/1e6, dir))
	}
	if err != nil {
		log.Warn(fmt.Sprintf("Old live-view pictures in %s not removed: %v", dir, err))
	}
}

func deleteOldPictures(ctx context.Context, dir, keep string) (n int, size int64, err error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if !info.IsDir() {
		return 0, 0, errors.New("it is not a directory")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return 0, 0, errors.New("it belongs to another user")
	}
	// From here on everything is relative to the open directory, which has to
	// be the one just looked at.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = root.Close() }()
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		return 0, 0, errors.New("it was replaced")
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, 0, err
	}
	var failed error
	for _, e := range entries {
		if ctx.Err() != nil {
			return n, size, nil // the rest goes next time
		}
		if !e.Type().IsRegular() || !isOldPicture(e.Name()) {
			continue
		}
		f, err := root.Lstat(e.Name())
		if err == nil {
			err = root.Remove(e.Name())
		}
		switch {
		case err == nil:
			n++
			size += f.Size()
		case !errors.Is(err, fs.ErrNotExist) && failed == nil:
			failed = err
		}
	}
	if failed != nil {
		return n, size, failed
	}
	if k, err := os.Stat(keep); err == nil && os.SameFile(info, k) {
		return n, size, nil
	}
	// Not os.Remove, which would also remove a file or a link.
	if err := syscall.Rmdir(dir); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, fs.ErrNotExist) {
		return n, size, fmt.Errorf("remove the empty directory: %w", err)
	}
	return n, size, nil
}
