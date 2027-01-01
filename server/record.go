package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// errConnectionLost is returned when the session bus goes away (for example
// when the session ends); systemd restarts the service.
var errConnectionLost = errors.New("DBus session connection lost")

// screencaster is one GNOME Shell screencast client (one DBus connection).
type screencaster interface {
	// Start begins a recording using the GNOME Shell filename template and
	// returns the file being written. It blocks until GNOME Shell answers,
	// however long that takes, or the connection goes away. Only
	// recorder.begin calls it.
	Start(template string) (string, error)
	// Stop ends this client's recording. It must not be called while Start
	// is waiting (see recorder.pending).
	Stop() error
	// Ping checks that the underlying DBus connection is alive.
	Ping() error
	// Reconnect replaces the DBus connection, which makes GNOME Shell drop
	// whatever the old one asked for. A waiting Start returns an error.
	Reconnect() error
}

// dbusCallTimeout bounds the calls that are answered at once (StopScreencast,
// GetActive), not Screencast.
const dbusCallTimeout = 10 * time.Second

// Waiting for the answer to a Screencast call. Starting means working through
// encoder pipelines until one plays. In a lab (GNOME 51, two cores, a busy
// disk) that took 9 s under moderate load, and about 60 s per request right
// after a login.
const (
	// screencastStartTimeout is when an unanswered request counts as failing
	// and is logged. It stays pending: see recorder.pending.
	screencastStartTimeout = 2 * time.Minute
	// screencastGiveUp is when a request is assumed never to be answered. Its
	// connection is then replaced before another one is sent.
	screencastGiveUp = 10 * time.Minute
)

// Waits between attempts to start after GNOME Shell refused one: the first,
// doubling to the longest.
const (
	startRetryMin = 5 * time.Second
	startRetryMax = 60 * time.Second
)

// GNOME Shell refuses Screencast and ScreencastArea while the
// org.gnome.desktop.lockdown key disable-save-to-disk is true (GDM sets it
// for its login screen; administrators can set it for users):
//
//	invocation.return_error_literal(ScreencastErrors,
//	    ScreencastError.SAVE_TO_DISK_DISABLED, 'Saving to disk is disabled');
//
// (js/dbusServices/screencast/screencastService.js, ScreencastAsync and
// ScreencastAreaAsync, unchanged from gnome-46 to main). js/misc/dbusErrors.js
// registers the domain with Gio.dbus_error_register_error as
// org.gnome.Shell.Screencast.Error.<CamelCase>, so SAVE_TO_DISK_DISABLED (2)
// arrives as the D-Bus error below with the message as its only body
// argument; godbus returns it as a dbus.Error whose Error() is the message.
// Were the domain ever left unregistered, GDBus would send the unmapped
// GError name instead (quark "shell-screencast-error", code 2).
const (
	saveToDiskDisabledName     = "org.gnome.Shell.Screencast.Error.SaveToDiskDisabled"
	saveToDiskDisabledUnmapped = "org.gtk.GDBus.UnmappedGError.Quark._shell_2dscreencast_2derror.Code2"
	saveToDiskDisabledMessage  = "Saving to disk is disabled"
)

// lockdownRetryDelay is how often the loop retries while the session's
// lockdown setting disables saving screencasts to disk.
const lockdownRetryDelay = 60 * time.Second

// isSaveToDiskDisabled reports whether err is GNOME Shell refusing to record
// because saving to disk is administratively disabled. That is a setting,
// not a transient fault, so the loop waits instead of exiting.
func isSaveToDiskDisabled(err error) bool {
	if err == nil {
		return false
	}
	var name string
	var de dbus.Error
	var dep *dbus.Error
	switch {
	case errors.As(err, &de):
		name = de.Name
	case errors.As(err, &dep) && dep != nil:
		name = dep.Name
	}
	if name == saveToDiskDisabledName || name == saveToDiskDisabledUnmapped {
		return true
	}
	return strings.Contains(err.Error(), saveToDiskDisabledMessage)
}

type dbusScreencaster struct {
	mu   sync.Mutex // Start runs on its own goroutine
	conn *dbus.Conn
}

// newDBusScreencaster connects to the session bus. Close releases it.
func newDBusScreencaster() (*dbusScreencaster, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, err
	}
	return &dbusScreencaster{conn: conn}, nil
}

func (d *dbusScreencaster) connection() *dbus.Conn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn
}

func (d *dbusScreencaster) object() dbus.BusObject {
	return d.connection().Object(dest, dbus.ObjectPath(objPath))
}

func (d *dbusScreencaster) Start(template string) (string, error) {
	var (
		ok   bool
		file string
	)
	// No timeout: giving up here would not take the request back.
	err := d.object().Call(startMethod, 0, template, map[string]dbus.Variant{}).Store(&ok, &file)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("GNOME Shell refused to start screencast")
	}
	return file, nil
}

func (d *dbusScreencaster) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), dbusCallTimeout)
	defer cancel()
	return d.object().CallWithContext(ctx, stopMethod, 0).Err
}

func (d *dbusScreencaster) Ping() error {
	return checkDBusConnection(d.connection())
}

func (d *dbusScreencaster) Reconnect() error {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return err
	}
	d.mu.Lock()
	old := d.conn
	d.conn = conn
	d.mu.Unlock()
	_ = old.Close()
	return nil
}

func (d *dbusScreencaster) Close() error { return d.connection().Close() }

type loopConfig struct {
	template    string
	segment     time.Duration // length of each recording segment
	pause       time.Duration // settle time after stopping the previous segment
	healthCheck time.Duration // DBus ping (and stall check) interval

	// retryDelay is the wait after a refused start; it doubles with every
	// further one up to retryMax (at least retryDelay).
	retryDelay, retryMax time.Duration
	// recoverDelay is used instead, once, after an unlock or a resume: the
	// shell may just not be ready yet. Zero means 500ms.
	recoverDelay time.Duration
	// startTimeout and giveUp are screencastStartTimeout and
	// screencastGiveUp if zero; tests shorten them.
	startTimeout, giveUp time.Duration
	// stallTimeout restarts the segment when its file has not changed for
	// this long while unlocked. Zero disables stall detection.
	stallTimeout time.Duration
	// events delivers lock/unlock/resume/screencast-error events; nil means
	// none (stall detection and the segment timer still apply).
	events sessionEvents
	// onLocked is told whether the session is locked, at the start and on
	// every change; nil means nobody asks.
	onLocked func(bool)
	// onRecording is told the file of every recording that has started; nil
	// means nobody asks.
	onRecording func(path string)
	// stat inspects the segment file; nil means os.Stat.
	stat func(string) (os.FileInfo, error)
	// lockdownRetry is the wait between attempts while saving to disk is
	// disabled. Zero means lockdownRetryDelay; tests shorten it.
	lockdownRetry time.Duration
}

// recorder is the record loop's state. Only active (if non-nil) may hold a
// recording; spare is idle and is where the next segment starts, because
// GNOME Shell allows one recording per D-Bus client.
type recorder struct {
	cfg           loopConfig
	a, b          screencaster
	active, spare screencaster
	file          string // file being written by active
	locked        bool

	// pending is the one Screencast request GNOME Shell has not answered yet.
	// While it is set no other request is sent, on either connection, and its
	// answer is acted on however late it comes. Dropping a request instead
	// does harm (js/dbusServices/screencast/screencastService.js, the same in
	// gnome-49, 50, 51 and, for this, main):
	//
	//   - ScreencastAsync never checks that the caller is still there. A call
	//     whose caller stopped waiting, or even disconnected, stays in the
	//     queue, is carried out in turn and delays the ones behind it.
	//   - If the caller is still connected the recording then starts, and
	//     nobody knows about it. A second call gets "already recording".
	//   - StopScreencast is no way out: while the recorder is starting,
	//     stopRecording() refuses, but StopScreencastAsync forgets the
	//     recorder and returns true all the same. The recording goes on and
	//     nothing but the caller disconnecting can end it. So never call Stop
	//     on a client with a pending start.
	//   - A caller that disconnects is safe: each recorder watches its
	//     sender, also if that is gone before the recorder exists, and
	//     _senderVanished() stops the pipeline and the session, both during
	//     the start and later. That is what ends a pending start when snoopy
	//     exits, and what Reconnect relies on for a request that is never
	//     answered (giveUp).
	pending *pendingStart
	overdue *time.Timer // pending has taken startTimeout, then giveUp

	// timer is for the next segment, or for the next attempt while nothing is
	// recording. It is not armed while a start is pending.
	timer *time.Timer

	retries int  // refused starts, for backoff
	quick   bool // use recoverDelay for the next retry
	// failing is when the current spell of refused or unanswered starts was
	// logged; zero if there is none. Each spell gets one line, and one when
	// recording starts.
	failing time.Time
	// lockdown: GNOME Shell refuses to record because saving to disk is
	// disabled; retries are quiet and paced by cfg.lockdownRetry.
	lockdown bool

	// Stall detection: last observed size/mtime of file and when it last
	// changed (or the segment started).
	lastSize   int64
	lastMod    time.Time
	lastChange time.Time
}

type pendingStart struct {
	sc     screencaster
	answer chan startAnswer // buffered: nobody may be left to read it
	late   bool             // startTimeout has passed
}

type startAnswer struct {
	file string
	err  error
}

// recordLoop records consecutive segments, alternating between the two
// screencasters, until ctx is cancelled (returns nil) or the DBus connection
// is lost (returns an error wrapping errConnectionLost). Nothing else ends it:
// a start that fails, the first one included, is retried here, because a new
// process would only put another request behind the ones GNOME Shell is still
// working on. The active recording is always stopped before it returns. A
// pending start is not waited for: the caller must close the connections,
// which cancels it.
//
// Besides the segment timer it reacts to session events: while the screen
// is locked GNOME Shell kills screencasts and refuses new ones, so the loop
// waits, and on unlock or resume starts a fresh segment at once (retrying
// with backoff while the shell is not ready). A stalled segment file
// (cfg.stallTimeout) also triggers a restart, as a fallback for anything the
// signals miss. All of them go through begin, which sends one request at a
// time.
//
// If the shell refuses with "Saving to disk is disabled" (the session's
// org.gnome.desktop.lockdown disable-save-to-disk setting), at startup or
// later, the loop logs once and retries quietly every cfg.lockdownRetry
// instead of failing; it logs again when recording finally starts.
func recordLoop(ctx context.Context, cfg loopConfig, a, b screencaster) error {
	if cfg.stat == nil {
		cfg.stat = os.Stat
	}
	if cfg.recoverDelay <= 0 {
		cfg.recoverDelay = 500 * time.Millisecond
	}
	if cfg.retryDelay <= 0 {
		cfg.retryDelay = cfg.recoverDelay
	}
	cfg.retryMax = max(cfg.retryMax, cfg.retryDelay)
	if cfg.startTimeout <= 0 {
		cfg.startTimeout = screencastStartTimeout
	}
	if cfg.giveUp <= 0 {
		cfg.giveUp = screencastGiveUp
	}
	if cfg.lockdownRetry <= 0 {
		cfg.lockdownRetry = lockdownRetryDelay
	}
	r := &recorder{cfg: cfg, a: a, b: b, spare: a, timer: stoppedTimer(), overdue: stoppedTimer()}
	defer r.timer.Stop()
	defer r.overdue.Stop()

	var events <-chan sessionEvent
	if cfg.events != nil {
		events = cfg.events.Events()
		r.setLocked(cfg.events.Locked())
	}

	defer func() {
		if r.active == nil {
			return
		}
		if err := r.active.Stop(); err != nil {
			log.Printf("Stop screencast on exit failed: %v", err)
		}
	}()

	if r.locked {
		log.Printf("Session is locked; recording will start when it is unlocked")
	} else {
		r.begin(r.spare)
	}

	healthCheckTicker := time.NewTicker(cfg.healthCheck)
	defer healthCheckTicker.Stop()

	for {
		var answer <-chan startAnswer
		if r.pending != nil {
			answer = r.pending.answer
		}
		select {
		case <-ctx.Done():
			log.Printf("Received shutdown signal, cleaning up...")
			return nil

		case <-healthCheckTicker.C:
			if err := r.ping(); err != nil {
				log.Printf("DBus session connection lost")
				return err
			}
			if reason := r.stalled(time.Now()); reason != "" {
				r.fresh(reason)
			}

		case ans := <-answer:
			if err := r.answered(ctx, ans); err != nil {
				return err
			}

		case <-r.overdue.C:
			if err := r.unanswered(ctx); err != nil {
				return err
			}

		case ev, ok := <-events:
			if !ok {
				log.Printf("Session events unavailable; relying on stall detection (-stall-timeout)")
				events = nil
				continue
			}
			// An answer that is already there is older than the event.
			if _, err := r.poll(ctx); err != nil {
				return err
			}
			r.event(ev)

		case <-r.timer.C:
			if r.active == nil && r.locked {
				continue // starting is refused while locked; unlock restarts
			}
			r.begin(r.spare)
		}
	}
}

func stoppedTimer() *time.Timer {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}

func (r *recorder) event(ev sessionEvent) {
	switch ev {
	case evLocked:
		if !r.locked {
			log.Printf("Session locked: GNOME Shell stops screencasts until unlock")
		}
		r.setLocked(true)
	case evUnlocked:
		r.setLocked(false)
		r.quick, r.retries = true, 0
		r.fresh("session unlocked")
	case evResumed:
		if r.locked {
			log.Printf("Resumed from suspend while locked; waiting for unlock")
			return
		}
		r.quick, r.retries = true, 0
		r.fresh("resumed from suspend")
	case evScreencastError:
		switch {
		case r.locked:
			// Expected: locking killed the recording. Clean up the dead
			// client; unlock starts the next segment.
			r.discard()
		case r.active != nil:
			r.fresh("GNOME Shell reported a screencast error")
		}
	}
}

func (r *recorder) setLocked(locked bool) {
	r.locked = locked
	if r.cfg.onLocked != nil {
		r.cfg.onLocked(locked)
	}
}

// fresh starts a new segment now. If a start is pending already, that is the
// new segment.
func (r *recorder) fresh(reason string) {
	if r.pending != nil {
		return
	}
	if !r.lockdown {
		log.Printf("Starting a fresh segment: %s", reason)
	}
	r.begin(r.spare)
}

// begin asks for a recording on sc, which must be idle, unless a request is
// pending. Every start goes through here. The active recording, if any, goes
// on until the new one has started, so that they overlap.
func (r *recorder) begin(sc screencaster) {
	if r.pending != nil {
		return
	}
	p := &pendingStart{sc: sc, answer: make(chan startAnswer, 1)}
	go func() {
		file, err := sc.Start(r.cfg.template)
		p.answer <- startAnswer{file, err}
	}()
	r.pending = p
	r.timer.Stop()
	r.overdue.Reset(r.cfg.startTimeout)
}

// poll handles the pending start's answer if it has arrived.
func (r *recorder) poll(ctx context.Context) (bool, error) {
	if r.pending == nil {
		return false, nil
	}
	select {
	case ans := <-r.pending.answer:
		return true, r.answered(ctx, ans)
	default:
		return false, nil
	}
}

// answered handles the answer to the pending start. It returns an error only
// if the connection is lost.
func (r *recorder) answered(ctx context.Context, ans startAnswer) error {
	sc := r.pending.sc
	r.pending = nil
	r.overdue.Stop()

	if ans.err == nil {
		r.started(ctx, sc, ans.file)
		return nil
	}
	if err := r.ping(); err != nil {
		return err
	}
	switch {
	case isSaveToDiskDisabled(ans.err):
		r.discard()
		r.spare = sc // the other client would get the same answer
		r.enterLockdown()
		r.timer.Reset(r.cfg.lockdownRetry)

	case r.active != nil:
		// GNOME Shell may not manage two recordings at once (or this client
		// is stuck): stop the current one and start again on its client.
		log.Printf("Start next screencast failed, falling back to stop/start: %v", ans.err)
		cur := r.active
		r.discard()
		sleepCtx(ctx, r.cfg.pause)
		if ctx.Err() == nil {
			r.begin(cur)
		}

	default:
		r.lockdown = false
		r.spare = r.other(sc)
		if r.locked {
			return nil // expected; unlock starts again
		}
		r.failed("Start screencast failed, retrying: %v", ans.err)
		r.timer.Reset(r.backoff())
	}
	return nil
}

// unanswered is called when the pending start has taken startTimeout, and
// again when it has taken giveUp.
func (r *recorder) unanswered(ctx context.Context) error {
	if done, err := r.poll(ctx); done || err != nil {
		return err
	}
	p := r.pending
	if p == nil {
		return nil
	}
	if !p.late {
		p.late = true
		r.failed("GNOME Shell has not answered a screencast request for %s; waiting up to %s before asking again", r.cfg.startTimeout, r.cfg.giveUp)
		r.overdue.Reset(r.cfg.giveUp - r.cfg.startTimeout)
		return nil
	}
	if err := p.sc.Reconnect(); err != nil {
		if perr := r.ping(); perr != nil {
			return perr
		}
		r.overdue.Reset(r.cfg.startTimeout) // still one request only
		return nil
	}
	// The active recording, if any, goes on: nothing says it is bad.
	r.pending = nil
	r.timer.Reset(r.backoff())
	return nil
}

// failed logs the first problem of a spell.
func (r *recorder) failed(format string, args ...any) {
	if !r.failing.IsZero() {
		return
	}
	r.failing = time.Now()
	log.Printf(format, args...)
}

// started makes sc's new recording the active one and stops the previous one.
func (r *recorder) started(ctx context.Context, sc screencaster, file string) {
	prev := r.active
	switch {
	case r.lockdown:
		log.Printf("Saving to disk is allowed again; started recording: %s", file)
	case !r.failing.IsZero():
		log.Printf("Recording started, %s after the first failure: %s", time.Since(r.failing).Round(time.Second), file)
	case prev != nil:
		log.Printf("Started next recording: %s", file)
	default:
		log.Printf("Started recording: %s", file)
	}
	r.active, r.spare, r.file = sc, r.other(sc), file
	if r.cfg.onRecording != nil {
		r.cfg.onRecording(file)
	}
	r.retries, r.quick, r.failing, r.lockdown = 0, false, time.Time{}, false
	r.lastSize, r.lastMod, r.lastChange = -1, time.Time{}, time.Now()
	if prev != nil {
		if err := prev.Stop(); err != nil {
			log.Printf("Stop previous screencast failed (may already be stopped): %v", err)
		}
		sleepCtx(ctx, r.cfg.pause)
	}
	r.timer.Reset(r.cfg.segment)
}

func (r *recorder) other(sc screencaster) screencaster {
	if sc == r.a {
		return r.b
	}
	return r.a
}

// enterLockdown switches to quiet, slow retries after GNOME Shell refused to
// record because saving to disk is disabled, logging once.
func (r *recorder) enterLockdown() {
	if r.lockdown {
		return
	}
	r.lockdown = true
	log.Printf("Recording is disabled by this session's lockdown setting (org.gnome.desktop.lockdown disable-save-to-disk); retrying every %s", r.cfg.lockdownRetry)
}

// discard stops the active client, if any, and forgets it. Errors are only
// logged: the shell has often dropped the recording already.
func (r *recorder) discard() {
	if r.active == nil {
		return
	}
	if err := r.active.Stop(); err != nil {
		log.Printf("Stop screencast failed (may already be stopped): %v", err)
	}
	r.spare = r.other(r.active)
	r.active = nil
}

// backoff returns the wait before the next attempt to start.
func (r *recorder) backoff() time.Duration {
	if r.quick {
		r.quick = false
		return r.cfg.recoverDelay
	}
	d := r.cfg.retryDelay
	for i := 0; i < r.retries && d < r.cfg.retryMax; i++ {
		d *= 2
	}
	r.retries++
	return min(d, r.cfg.retryMax)
}

func (r *recorder) ping() error {
	for _, sc := range []screencaster{r.a, r.b} {
		if err := sc.Ping(); err != nil {
			return fmt.Errorf("%w: %v", errConnectionLost, err)
		}
	}
	return nil
}

// stalled reports why the active segment should be restarted, or "".
//
// GNOME Shell's pipeline is damage driven, but pipewiresrc runs with
// keepalive-time=1000 (screencastService.js), so even a static screen yields
// about one frame per second. Those frames are tiny, though, and the muxer
// and filesink buffer output, so a file on a static screen can go minutes
// without a visible size or mtime change. A false positive costs only an
// extra (overlapping) segment file, while a missed stall loses recording,
// so the default timeout (5m) errs on the side of restarting; it fires at
// most once per timeout because a restart resets the clock. Checks run on
// the health-check ticker, and never while locked (nothing can record).
func (r *recorder) stalled(now time.Time) string {
	if r.cfg.stallTimeout <= 0 || r.locked || r.active == nil {
		return ""
	}
	fi, err := r.cfg.stat(r.file)
	if err == nil && (fi.Size() != r.lastSize || !fi.ModTime().Equal(r.lastMod)) {
		r.lastSize, r.lastMod, r.lastChange = fi.Size(), fi.ModTime(), now
		return ""
	}
	if now.Sub(r.lastChange) < r.cfg.stallTimeout {
		return ""
	}
	r.lastChange = now // at most one restart per stallTimeout, even if it fails
	if err != nil {
		return fmt.Sprintf("segment file unreadable for %s (%v)", r.cfg.stallTimeout, err)
	}
	return fmt.Sprintf("segment file %s unchanged for %s", r.file, r.cfg.stallTimeout)
}

// sleepCtx sleeps for d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
