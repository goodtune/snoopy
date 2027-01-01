package camera

import (
	"context"
	"errors"
	"fmt"

	"snoopy/internal/camera/activity"
)

// whyOff says what is wrong with the model, and which command helps.
func whyOff(cfg Config, err error) string {
	command, where := "sudo snoopy-camera fetch-model", ""
	if cfg.ActivityModel != activity.DefaultDir {
		where = " --dir " + cfg.ActivityModel
	}
	stale, isStale := errors.AsType[*activity.StaleError](err)
	switch {
	case isStale && stale.Source == activity.Imported:
		return fmt.Sprintf("%v; run snoopy-camera import-model%s again with the model's files, then restart the camera", err, where)
	case isStale:
		return fmt.Sprintf("%v; run: %s%s, then restart the camera", err, command, where)
	case errors.Is(err, activity.ErrNoModel):
		return fmt.Sprintf("%v; run: %s%s, then restart the camera", activity.ErrNoModel, command, where)
	}
	return err.Error()
}

// classify counts what the screen shows until ctx is done. It uses the
// pictures that the director has decoded anyway. Nothing else depends on it:
// if it cannot start, it says so once and the camera goes on without it.
// Results are not logged, because they tell what a person does.
func classify(ctx context.Context, cfg Config, screen func() *activity.Frame, in *instruments) {
	c, info, err := activity.Open(cfg.ActivityLibrary, cfg.ActivityModel, cfg.ActivityLimits)
	if err != nil {
		in.log.Warn("WARNING: activity classification is off: " + whyOff(cfg, err))
		return
	}
	defer func() {
		if err := c.Close(); err != nil {
			in.log.Warn(fmt.Sprintf("WARNING: activity classification: %v", err))
		}
	}()
	in.log.Info(fmt.Sprintf("classifying the screen every %v with %s (ONNX Runtime %s) as one of %v or %s",
		cfg.ActivityInterval, info.Model, info.Runtime, activity.Activities, activity.Unknown))
	(&activity.Sampler{Classifier: c, Latest: screen, Metrics: in, Log: in.log}).Run(ctx, cfg.ActivityInterval)
}
