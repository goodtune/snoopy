package camera

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"snoopy/internal/camera/clip"
	"snoopy/internal/camera/stills"
	"snoopy/internal/telemetry"
)

// newStills returns what keeps the pictures that were classified, and what
// has to run for that, or nil for what is not needed. Old pictures are deleted
// also after the setting was turned off.
func newStills(cfg Config, version string, in *instruments) (keep func(stills.Picture), run func(context.Context), err error) {
	on := cfg.Frames && cfg.Activity != ActivityOff
	if !on {
		if _, err := os.Stat(cfg.FramesDir); err != nil {
			return nil, nil, nil //nolint:nilerr // there is nothing to look after
		}
	}
	host, err := os.Hostname() // as in service.instance.id
	if err != nil {
		host = cfg.Name
	}
	k, err := stills.New(stills.Options{
		Dir: cfg.FramesDir, Keep: time.Duration(cfg.FramesDays) * 24 * time.Hour, Free: uint64(cfg.VideoFreeGB) << 30, //nolint:gosec // validated
		FreeBytes: freeBytes,
		OldestVideo: func() (time.Time, bool) {
			if !cfg.Video { // then nobody deletes it
				return time.Time{}, false
			}
			return clip.Oldest(cfg.VideoDir)
		},
		Software: strings.TrimSpace("snoopy-camera " + version), Host: host, Comment: "service.instance.id=" + host,
		Saved: in.stillSaved, Dropped: in.stillDropped, Deleted: in.stillDeleted,
		Log: func(err error) {
			if err != nil {
				in.log.Warn(fmt.Sprintf("NOT saving the classified pictures of the screen: %v", err))
				return
			}
			in.log.Info("saving the classified pictures of the screen again")
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("frames directory: %w", err)
	}
	if !on {
		return nil, k.Run, nil
	}
	return k.Add, func(ctx context.Context) {
		in.log.Info("saving the pictures of the screen that are classified", telemetry.LocalText("saving the pictures of the screen that are classified in %s", cfg.FramesDir))
		k.Run(ctx)
	}, nil
}
