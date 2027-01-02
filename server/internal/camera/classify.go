package camera

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/remote"
	"snoopy/internal/camera/stills"
	"snoopy/internal/telemetry"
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
// Results are neither logged nor saved, because they tell what a person does.
// The pictures that were classified go to keep, which may be nil. saved gets
// the use of the models.
func classify(ctx context.Context, cfg Config, screen func() *activity.Frame, keep func(stills.Picture), saved *onDemand, in *instruments) {
	r := cfg.ActivityRemote
	useRemote := cfg.Activity == ActivityRemote
	if useRemote && !r.HasCredential() {
		useRemote = false
		in.log.Warn(fmt.Sprintf("WARNING: remote activity classification is off, and no picture is sent: there is no key; set %s (or %s) in /etc/snoopy/camera.conf",
			EnvName(remoteKey), EnvName(remoteAuthToken)), telemetry.AlsoLocal)
	}
	c, info, err := activity.Open(cfg.ActivityLibrary, cfg.ActivityModel, cfg.ActivityLimits)
	switch {
	case err != nil && !useRemote:
		in.log.Warn("WARNING: activity classification is off: " + whyOff(cfg, err))
		return
	case err != nil:
		c = nil
		in.log.Warn("WARNING: there is no local activity classification to fall back to: "+whyOff(cfg, err), telemetry.AlsoLocal)
	}
	local := ""
	if c != nil {
		local = fmt.Sprintf("%s (ONNX Runtime %s)", info.Model, info.Runtime)
	}
	var models models
	if c != nil {
		l := &shared{c: c}
		c, models.local = l, once{l}
	}
	var sent []byte // the last picture that the remote model answered
	if !useRemote {
		in.log.Info(fmt.Sprintf("classifying the screen every %v with %s as one of %v or %s",
			cfg.ActivityInterval, local, activity.Activities, activity.Unknown))
	} else {
		c = activity.NewFallback(newRemote(r, func(b []byte) { sent = b }, in), c, in, in.log)
		in.log.Info(remoteLine(cfg, local), telemetry.AlsoLocal)
		if plain(r.URL) {
			in.log.Warn("WARNING: the connection to the remote activity classification is not encrypted: others on the network can see the pictures of the screen and the key", telemetry.AlsoLocal)
		}
	}
	if useRemote {
		own := newRemote(r, nil, in)
		defer func() { _ = own.Close() }()
		models.remote = own
	}
	saved.models.Store(&models)
	defer func() {
		saved.models.Store(nil)
		if err := c.Close(); err != nil {
			in.log.Warn(fmt.Sprintf("WARNING: activity classification: %v", err))
		}
	}()
	s := &activity.Sampler{Classifier: c, Latest: screen, Metrics: in, Log: in.log}
	if keep != nil {
		s.Keep = func(f activity.Frame, by activity.Source) {
			if by != activity.Remote {
				sent = nil
			}
			keep(still(f, sent, r.Width, r.Height))
		}
	}
	s.Run(ctx, cfg.ActivityInterval)
}

// still is the picture to keep of f: what was sent to a remote model, or else
// what would have been. The small square that the local model sees shows too
// little.
func still(f activity.Frame, sent []byte, w, h int) stills.Picture {
	p := stills.Picture{At: f.At, User: f.User, JPEG: func() ([]byte, error) { return sent, nil }}
	if sent == nil {
		p.JPEG = func() ([]byte, error) { return remote.JPEG(f, w, h) }
	}
	return p
}

// remoteLine tells the administrator what leaves the computer, and where to.
func remoteLine(cfg Config, local string) string {
	r := cfg.ActivityRemote
	if local == "" {
		local = "nothing"
	}
	return fmt.Sprintf("classifying the screen every %v with the remote model %s: PICTURES OF THE WHOLE SCREEN, at most %dx%d, ARE SENT TO %s; if that fails, %s is used",
		cfg.ActivityInterval, r.Model, r.Width, r.Height, r.Host(), local)
}

// newRemote returns the remote model with our transport: each request has one
// span (instruments.beginRemote) and the HTTP metrics.
func newRemote(r remote.Config, sent func([]byte), in *instruments) *remote.Classifier {
	t := http.DefaultTransport.(*http.Transport).Clone() // honours HTTPS_PROXY and NO_PROXY
	return remote.New(r, remote.Options{
		Transport: in.Transport(t, func(*http.Request) bool { return true }),
		Begin:     in.beginRemote,
		Sent:      sent,
	})
}

// plain reports whether a connection to address crosses a network
// unencrypted.
func plain(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() == "localhost" {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err != nil || !ip.IsLoopback()
}
