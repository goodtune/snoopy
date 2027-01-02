// Package camera implements snoopy-camera: a system service that presents
// the desktop's screen to a video recorder (NVR) as an ONVIF network camera.
//
// The recorder (a user service) sends its newest pictures over a local
// socket. The camera shows the ones that belong to the user whose session is
// on the screen, and otherwise says why there is nothing to show. It is a
// service of its own so that the camera is there from boot, whoever is
// logged in, and so that the camera's password is out of the user's reach.
package camera

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net/http"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"snoopy/internal/attest/logind"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/onvif"
	"snoopy/internal/telemetry"
)

// What the camera says when there is no screen to show.
const (
	msgLocked    = "Locked"
	msgNobody    = "Nobody is logged in"
	msgNoPicture = "Snoopy isn't recording"
	msgWaiting   = "Waiting for the screen"
	msgUnknown   = "Can't tell who is logged in"
)

// settle is how long a recorder may take to send its first picture after
// someone logs in or unlocks the screen: recording starts again then, and
// GNOME writes a still screen to disk in batches.
const settle = time.Minute

// sessions finds the session on the screen (logind; faked in tests).
type sessions interface {
	ActiveSession(seat string) (*logind.Session, error)
}

// subject is what the camera is looking at.
type subject struct {
	user   string // whose session is on the screen and unlocked, or ""
	uid    uint32
	screen bool // their screen is shown, not a message
}

// director decides, picture by picture, what the camera shows.
type director struct {
	cfg      Config
	src      *source
	sessions sessions
	motion   *motion
	in       *instruments

	shown    atomic.Pointer[image.YCbCr]
	onMotion func(bool)
	subject  atomic.Pointer[subject]
	screen   atomic.Pointer[activity.Frame] // the screen as it is shown, or nil

	computer collector
	visitors *visitors
	metrics  metrics
	measured time.Time // when metrics were read

	base     *image.YCbCr // the screen or slate, without the stamp
	msg      string       // the slate shown, "" for the screen
	uid      uint32
	user     string
	since    time.Time // when uid's unlocked session came to the screen
	seq      uint64
	stamped  string
	reported bool
	badSeq   uint64
}

func newDirector(cfg Config, src *source, s sessions, onMotion func(bool), in *instruments) *director {
	d := &director{
		cfg: cfg, src: src, sessions: s, in: in, onMotion: onMotion,
		motion:   newMotion(cfg.MotionPercent, cfg.MotionHold),
		computer: collector{root: "/"},
		visitors: loadVisitors(visitsFile(cfg.stateDir), in.log),
	}
	// Something to encode until the first step.
	d.base = slate(cfg.Width, cfg.Height, msgNoPicture)
	d.shown.Store(cloneCanvas(d.base))
	d.subject.Store(&subject{})
	return d
}

func (d *director) picture() *image.YCbCr { return d.shown.Load() }

// decide returns the picture to show now, or the message to show instead.
func (d *director) decide(now time.Time) (picture, uint32, string) {
	s, err := d.sessions.ActiveSession("seat0")
	switch {
	case err != nil:
		d.since = time.Time{}
		return picture{}, 0, msgUnknown
	case s == nil || s.Class != "user" && s.Class != "user-early" && s.Class != "user-light" && s.Class != "user-incomplete":
		d.since = time.Time{}
		return picture{}, 0, msgNobody
	}
	if s.LockedHint {
		d.since = time.Time{}
		return picture{}, s.UID, msgLocked
	}
	if d.since.IsZero() || s.UID != d.uid {
		d.since = now
	}
	d.user = s.Name
	d.visitors.seen(s.Name, now)
	// A picture from before the screen was locked is not what is on it now.
	p, ok := d.src.newest(s.UID)
	switch fresh := ok && !p.at.Before(d.since); {
	case fresh && now.Sub(p.at) <= d.cfg.StaleAfter:
		return p, s.UID, ""
	case !fresh && now.Sub(d.since) < settle:
		return picture{}, s.UID, msgWaiting
	}
	return picture{}, s.UID, msgNoPicture
}

// step updates the picture and the motion state. It is called about twice a
// second.
func (d *director) step(now time.Time) {
	// Read all the time, so that the rates are always recent.
	fresh := now.Sub(d.measured) >= measureEvery || now.Before(d.measured)
	if fresh {
		d.metrics, d.measured = d.computer.collect(now), now
	}
	d.user = ""
	p, uid, msg := d.decide(now)
	switch {
	case msg != "":
		idle := msg == msgNobody || msg == msgLocked
		if changed := msg != d.msg || uid != d.uid; changed || idle && fresh {
			if changed {
				d.in.log.Info(fmt.Sprintf("showing %q", msg), d.who(uid)...)
			}
			d.show(msg, idle, now)
		}
	case p.seq == d.badSeq:
		// The last picture could not be read; keep what is shown.
	case d.msg != "" || uid != d.uid || p.seq != d.seq:
		c, r, err := decodeOnto(p.jpeg, d.cfg.Width, d.cfg.Height)
		if err != nil {
			d.in.log.Warn(fmt.Sprintf("unreadable picture from uid %d: %v", uid, err), d.who(uid)...)
			d.badSeq = p.seq
			break
		}
		if d.msg != "" || uid != d.uid || d.seq == 0 {
			d.in.log.Info(fmt.Sprintf("showing the screen of uid %d", uid), d.who(uid)...)
			d.motion.reset()
			d.motion.trigger(now)
		}
		d.motion.screen(c, r, now)
		d.base, d.msg, d.stamped = c, "", ""
		d.seq = p.seq
		d.screen.Store(&activity.Frame{Image: c, Rect: r, ID: p.seq, At: p.at, User: d.user})
	}
	d.uid = uid
	d.in.show(d.msg)
	if s := (subject{user: d.user, uid: uid, screen: d.msg == ""}); s != *d.subject.Load() {
		d.subject.Store(&s)
	}
	if s := d.cfg.Name + "  " + now.Format("2006-01-02 15:04:05"); s != d.stamped {
		c := cloneCanvas(d.base)
		stamp(c, s)
		d.shown.Store(c)
		d.stamped = s
	}
	if a := d.motion.active(now); a != d.reported {
		d.reported = a
		if a {
			d.in.motionEvents.Add(context.Background(), 1)
		}
		d.onMotion(a)
	}
}

// who returns log attributes that name the user.
func (d *director) who(uid uint32) []any {
	var as []any
	if uid != 0 {
		as = append(as, "uid", uid)
	}
	if d.user != "" {
		as = append(as, "user", d.user)
	}
	return as
}

// measureEvery is how often the dashboard's figures are updated.
const measureEvery = 5 * time.Second

func (d *director) show(msg string, idle bool, now time.Time) {
	if idle {
		d.base = dashboard(d.cfg.Width, d.cfg.Height, msg, d.cfg.IdleText, d.cfg.IdlePanels, d.metrics, d.visitors.list, now)
		d.motion.stop()
	} else {
		d.base = slate(d.cfg.Width, d.cfg.Height, msg)
	}
	d.msg, d.stamped = msg, ""
	d.screen.Store(nil)
	d.motion.reset()
}

func visitsFile(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "recent-users.json")
}

// stepEvery is how often the director looks at the session and for a new
// picture (the recorder sends one a second).
const stepEvery = 500 * time.Millisecond

func (d *director) run(ctx context.Context) {
	t := time.NewTicker(stepEvery)
	defer t.Stop()
	for {
		d.step(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// logindSessions reconnects to the system bus after an error.
type logindSessions struct{ c *logind.Client }

func (l *logindSessions) ActiveSession(seat string) (*logind.Session, error) {
	if l.c == nil {
		c, err := logind.Connect()
		if err != nil {
			return nil, err
		}
		l.c = c
	}
	s, err := l.c.ActiveSession(seat)
	if err != nil {
		_ = l.c.Close()
		l.c = nil
	}
	return s, err
}

// Options are Run's dependencies.
type Options struct {
	Version   string
	Telemetry *telemetry.Telemetry
}

// Run serves the camera until ctx is done.
func Run(ctx context.Context, cfg Config, o Options) error {
	return run(ctx, cfg, o, &logindSessions{})
}

func run(ctx context.Context, cfg Config, o Options, who sessions) error {
	in := newInstruments(o.Telemetry)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return errors.New("ffmpeg not found in PATH")
	}
	names, err := availableEncoders(ctx, ffmpeg)
	if err != nil {
		return err
	}
	id, err := deviceID(cfg.machineID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	l, err := listenFrames(cfg.Socket)
	if err != nil {
		return fmt.Errorf("frame socket: %w", err)
	}
	src := newSource(in)

	rtsp, err := startRTSP(cfg.Addr, cfg.RTSPPort, cfg.User, cfg.Password, in)
	if err != nil {
		_ = l.Close()
		return err
	}
	defer rtsp.close()

	var dir *director
	dev := &onvif.Device{
		Name: cfg.Name, Version: o.Version, UUID: id, MAC: cfg.MAC,
		User: cfg.User, Password: cfg.Password,
		RTSPPort: cfg.RTSPPort, HTTPPort: cfg.ONVIFPort,
		Width: cfg.Width, Height: cfg.Height, FPS: cfg.FPS,
		GOP: keyframeSeconds * cfg.FPS, BitrateKbps: maxBitrateKbps,
		H264Profile:  rtsp.profile,
		Snapshot:     func() ([]byte, error) { return jpegOf(dir.picture()) },
		Web:          newWebAPI(func() ([]byte, error) { return jpegOf(dir.picture()) }, in),
		Log:          in.log,
		OnRequest:    in.onvifRequest,
		OnAuthFailed: in.authFailed,
		Wrap:         in.http,
	}
	saved := newOnDemand(cfg.ArchiveClassifyLimit)
	if cfg.ArchiveToken != "" {
		dev.Wrap = func(h http.Handler) http.Handler { return in.http(serveArchive(cfg, o.Version, saved, dev, in, h)) }
	}
	dev.Init()
	dir = newDirector(cfg, src, who, dev.SetMotion, in)
	publish := rtsp.publish
	var st *store
	if cfg.Video {
		st, err = newStore(cfg, func() {
			// Only what shows the user's own screen replaces their recording.
			if s := dir.subject.Load(); s.screen {
				src.saved(s.uid)
			}
		}, in)
		if err != nil {
			_ = l.Close()
			return err
		}
		publish = func(au accessUnit) {
			rtsp.publish(au)
			st.add(saveFrame{au: au, at: time.Now(), user: dir.subject.Load().user})
		}
	}
	enc := &encoder{
		ffmpeg: ffmpeg, names: names, w: cfg.Width, h: cfg.Height, fps: cfg.FPS,
		picture: dir.picture, publish: publish, in: in,
		minBackoff: time.Second, maxBackoff: 30 * time.Second,
	}

	in.observe()

	httpLn, err := dev.Listen(cfg.Addr)
	if err != nil {
		_ = l.Close()
		return err
	}
	ports := fmt.Sprintf("camera %q: ONVIF on port %d, RTSP on port %d", cfg.Name, cfg.ONVIFPort, cfg.RTSPPort)
	// The name to sign in with is half of what it takes.
	in.log.Info(ports, telemetry.LocalText("%s, signing in as %q", ports, cfg.User))
	if cfg.ArchiveToken != "" {
		in.log.Info("the archive of saved video and frames is served on the ONVIF port, also as an MCP server at /mcp, to whoever has its token")
	}

	var wg sync.WaitGroup
	wg.Go(func() { dir.run(ctx) })
	wg.Go(func() { enc.run(ctx) })
	wg.Go(func() {
		if err := src.serve(ctx, l); err != nil {
			cancel(err)
		}
	})
	wg.Go(func() {
		if err := dev.Serve(ctx, httpLn); err != nil {
			cancel(err)
		}
	})
	if st != nil {
		wg.Go(func() { st.run(ctx) })
	}
	keep, tidy, err := newStills(cfg, o.Version, in)
	if err != nil {
		cancel(err)
	}
	if tidy != nil {
		wg.Go(func() { tidy(ctx) })
	}
	if err == nil && cfg.Activity != ActivityOff {
		wg.Go(func() { classify(ctx, cfg, dir.screen.Load, keep, saved, in) })
	}
	if cfg.Discovery {
		wg.Go(func() { dev.Discover(ctx) })
	}
	if all := services(cfg, rtsp.server.NetListener().Addr(), o.Version); len(all) > 0 {
		wg.Go(func() { advertise(ctx, cfg.Name, all, in.log) })
	}
	<-ctx.Done()
	wg.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
