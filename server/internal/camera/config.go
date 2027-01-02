package camera

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"snoopy/internal/archive"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/remote"
	"snoopy/internal/camera/frames"
)

// EnvPrefix is prepended to a flag's name (upper-cased, "-" replaced by
// "_") to form the environment variable that supplies its default.
const EnvPrefix = "SNOOPY_CAMERA_"

// Config is the validated snoopy-camera configuration.
type Config struct {
	Addr          string
	ONVIFPort     int
	RTSPPort      int
	User          string
	Password      string
	Name          string
	Width, Height int
	FPS           int
	Socket        string
	StaleAfter    time.Duration
	MotionPercent float64
	MotionHold    time.Duration
	MAC           string
	Discovery     bool
	IdlePanels    []string
	IdleText      string
	Video         bool
	VideoDir      string
	VideoSegment  time.Duration
	VideoDays     int
	VideoFreeGB   int

	Activity         ActivityMode
	ActivityInterval time.Duration
	ActivityModel    string
	ActivityLibrary  string
	ActivityLimits   activity.Overrides // of what the model recommends
	ActivityRemote   remote.Config

	Frames     bool // save the pictures that are classified
	FramesDir  string
	FramesDays int

	ArchiveToken         string        // "": the archive is not served
	ArchiveMaxClip       time.Duration // longest video for one request
	ArchiveClassifyLimit int           // for each minute; 0: never

	ShowVersion bool

	machineID string // file with the machine ID
	stateDir  string // "": keep nothing
}

// ActivityMode is who classifies the screen. Each step is for the
// administrator to take, because the last one sends pictures away.
type ActivityMode string

// Modes.
const (
	ActivityOff    ActivityMode = "off"
	ActivityLocal  ActivityMode = "local"
	ActivityRemote ActivityMode = "remote" // and the local model, if it fails
)

func (m *ActivityMode) String() string { return string(*m) }

// Set implements flag.Value. Up to version 0.7.0 the setting was a switch.
func (m *ActivityMode) Set(v string) error {
	switch v = strings.ToLower(v); v {
	case string(ActivityOff), string(ActivityLocal), string(ActivityRemote):
		*m = ActivityMode(v)
		return nil
	case "yes":
		v = "true"
	case "no":
		v = "false"
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return errors.New("must be off, local or remote")
	}
	if *m = ActivityOff; on {
		*m = ActivityLocal
	}
	return nil
}

// IsBoolFlag lets -activity alone mean what it did when it was a switch. A
// mode has to follow an equals sign: -activity=remote.
func (*ActivityMode) IsBoolFlag() bool { return true }

// box is a flag for a size, WIDTHxHEIGHT.
type box struct{ w, h *int }

func (b box) String() string {
	if b.w == nil {
		return ""
	}
	return fmt.Sprintf("%dx%d", *b.w, *b.h)
}

// Set implements flag.Value.
func (b box) Set(v string) error {
	w, h, ok := strings.Cut(strings.ToLower(v), "x")
	x, errW := strconv.Atoi(w)
	y, errH := strconv.Atoi(h)
	if !ok || errW != nil || errH != nil {
		return errors.New("must be WIDTHxHEIGHT, e.g. 1280x720")
	}
	*b.w, *b.h = x, y
	return nil
}

// The credentials for the remote model. They are not flags: other users can
// see command lines.
const (
	remoteKey       = "activity-remote-key"
	remoteAuthToken = "activity-remote-auth-token"
)

// archiveToken gives access to everything that was saved. It is not a flag
// either.
const archiveToken = "archive-token"

// remoteFlags defines the settings of the remote model, with their defaults.
func remoteFlags(fs *flag.FlagSet, r *remote.Config) {
	r.Width, r.Height = remote.DefaultWidth, remote.DefaultHeight
	fs.StringVar(&r.URL, "activity-remote-url", remote.DefaultURL, usage("activity-remote-url", "With -activity=remote: base URL (without /v1) of the Anthropic Messages API, or of a gateway that offers it, which gets pictures of the whole screen. The key is only an environment variable: "+EnvName(remoteKey)))
	fs.StringVar(&r.Model, "activity-remote-model", remote.DefaultModel, usage("activity-remote-model", "Model to ask there"))
	fs.DurationVar(&r.Timeout, "activity-remote-timeout", remote.DefaultTimeout, usage("activity-remote-timeout", "How long to wait for its answer"))
	fs.Var(box{&r.Width, &r.Height}, "activity-remote-size", usage("activity-remote-size", "Largest picture to send, `WIDTHxHEIGHT`; the screen is scaled down to fit"))
	fs.Var(Share{&r.Confidence}, "activity-remote-confidence", usage("activity-remote-confidence", "How confident, `0-1`, the model has to say it is; below it the screen counts as unknown (empty: do not ask)"))
}

func remoteCredentials(lookupEnv func(string) (string, bool), r *remote.Config) {
	get := func(name string) string { v, _ := lookupEnv(EnvName(name)); return strings.TrimSpace(v) }
	r.Key, r.AuthToken = get(remoteKey), get(remoteAuthToken)
}

// RemoteFromEnv returns the settings of the remote model alone, for a command
// that tries it.
func RemoteFromEnv(lookupEnv func(string) (string, bool)) (remote.Config, error) {
	var r remote.Config
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	remoteFlags(fs, &r)
	errs := fromEnv(fs, lookupEnv)
	remoteCredentials(lookupEnv, &r)
	if errs = append(errs, checkRemote(r)...); len(errs) > 0 {
		return r, errors.New(strings.Join(errs, "; "))
	}
	return r, nil
}

// checkRemote returns what is wrong with r. The URL is not repeated: someone
// may have put a password into it.
func checkRemote(r remote.Config) (errs []string) {
	u, err := url.Parse(r.URL)
	switch {
	case err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "":
		errs = append(errs, "-activity-remote-url must be like https://gateway.example.com")
	case u.User != nil:
		errs = append(errs, "-activity-remote-url must not contain a user name or password: set "+EnvName(remoteKey))
	case strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1"):
		errs = append(errs, "-activity-remote-url must not end in /v1, which is added")
	}
	if strings.TrimSpace(r.Model) == "" {
		errs = append(errs, "-activity-remote-model must not be empty")
	}
	if r.Timeout < time.Second || r.Timeout > 2*time.Minute {
		errs = append(errs, "-activity-remote-timeout must be 1s-2m")
	}
	if r.Width < 160 || r.Width > 3840 || r.Height < 90 || r.Height > 2160 {
		errs = append(errs, "-activity-remote-size must be between 160x90 and 3840x2160")
	}
	if r.Key != "" && r.AuthToken != "" {
		errs = append(errs, fmt.Sprintf("set only one of %s and %s", EnvName(remoteKey), EnvName(remoteAuthToken)))
	}
	return errs
}

// fromEnv makes the environment's values the flags' defaults, so that -help
// shows what is in effect, and returns what is wrong with them. The password
// is left to the caller.
func fromEnv(fs *flag.FlagSet, lookupEnv func(string) (string, bool)) (errs []string) {
	fs.VisitAll(func(f *flag.Flag) {
		v, ok := lookupEnv(EnvName(f.Name))
		if v = strings.TrimSpace(v); !ok || v == "" || f.Name == "version" || f.Name == "password" {
			return
		}
		if f.Name == "discovery" || f.Name == "video" || f.Name == "frames" {
			switch strings.ToLower(v) {
			case "yes":
				v = "true"
			case "no":
				v = "false"
			}
		}
		if err := f.Value.Set(v); err != nil {
			errs = append(errs, fmt.Sprintf("%s=%q: %v", EnvName(f.Name), v, err))
			return
		}
		f.DefValue = f.Value.String()
	})
	return errs
}

// Share is a flag for a number from 0 to 1 that may be left out (nil).
type Share struct{ P **float64 }

func (s Share) String() string {
	if s.P == nil || *s.P == nil {
		return ""
	}
	return strconv.FormatFloat(**s.P, 'g', -1, 64)
}

// Set implements flag.Value.
func (s Share) Set(v string) error {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= 1) {
		return errors.New("must be 0-1")
	}
	*s.P = &f
	return nil
}

// EnvName returns the environment variable for flag name.
func EnvName(name string) string {
	return EnvPrefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

func usage(name, text string) string { return fmt.Sprintf("%s (env %s)", text, EnvName(name)) }

// ParseConfig builds the configuration from the environment and the command
// line (flag > SNOOPY_CAMERA_* > built-in default). It writes -help output
// to out. Errors wrap flag.ErrHelp for -help; any other error means exit
// status 2. The password and the keys never appear in the help text or in an error.
func ParseConfig(lookupEnv func(string) (string, bool), args []string, out io.Writer) (Config, error) {
	fs := flag.NewFlagSet("snoopy-camera", flag.ContinueOnError)
	fs.SetOutput(out)
	c := Config{Activity: ActivityOff, machineID: "/etc/machine-id", stateDir: os.Getenv("STATE_DIRECTORY")}
	var size, idle string
	fs.StringVar(&c.Addr, "addr", "0.0.0.0", usage("addr", "Bind address for ONVIF and RTSP"))
	fs.IntVar(&c.ONVIFPort, "onvif-port", 8000, usage("onvif-port", "ONVIF port (HTTP)"))
	fs.IntVar(&c.RTSPPort, "rtsp-port", 8555, usage("rtsp-port", "RTSP port (TCP)"))
	fs.StringVar(&c.User, "user", "", usage("user", "User name the video recorder signs in with (required)"))
	password := fs.String("password", "", usage("password", "Password the video recorder signs in with (required; use the environment variable, command lines are visible to other local users)"))
	fs.StringVar(&c.Name, "name", "", usage("name", "Camera name, also printed on the picture (empty: the host name)"))
	fs.StringVar(&size, "size", "1920x1080", usage("size", "Picture size, WIDTHxHEIGHT; the screen is scaled to fit"))
	fs.IntVar(&c.FPS, "fps", 5, usage("fps", "Frames per second"))
	fs.StringVar(&c.Socket, "socket", frames.DefaultSocket, usage("socket", "Unix socket the recorder sends pictures to"))
	fs.DurationVar(&c.StaleAfter, "stale-after", 3*time.Minute, usage("stale-after", "Say that Snoopy isn't recording when no picture has arrived for this long"))
	fs.Float64Var(&c.MotionPercent, "motion-percent", 0.1, usage("motion-percent", "Share of the screen, in percent, that has to change to count as motion"))
	fs.DurationVar(&c.MotionHold, "motion-hold", 30*time.Second, usage("motion-hold", "How long motion lasts after the last change"))
	fs.StringVar(&c.MAC, "mac", "", usage("mac", "MAC address to report (empty: that of the interface the video recorder connects to)"))
	fs.BoolVar(&c.Discovery, "discovery", true, usage("discovery", "Let video recorders (ONVIF, UDP 3702) and snoopy-hub and VLC (mDNS) find the camera on the local network"))
	fs.StringVar(&idle, "idle-panels", strings.Join(panels, ","), usage("idle-panels", "What to show about this computer while nobody is using it, in this order; none shows only why"))
	fs.StringVar(&c.IdleText, "idle-text", "", usage("idle-text", "A line of your own to show while nobody is using this computer"))
	fs.BoolVar(&c.Video, "video", true, usage("video", "Save the video in -video-dir"))
	fs.StringVar(&c.VideoDir, "video-dir", "/var/lib/snoopy-camera/video", usage("video-dir", "Directory for saved video"))
	fs.DurationVar(&c.VideoSegment, "video-segment", 30*time.Minute, usage("video-segment", "Length of one video file"))
	fs.IntVar(&c.VideoDays, "video-days", 30, usage("video-days", "Delete saved video after this many days (0 keeps it)"))
	fs.IntVar(&c.VideoFreeGB, "video-free-gb", 10, usage("video-free-gb", "Gigabytes to leave free on the disk: the oldest video is deleted first"))
	fs.Var(&c.Activity, "activity", usage("activity", "Classify what is on the screen (gaming, terminal, web_browsing...) and count it in the metrics. `MODE` is off, local (on this computer; needs a model: run snoopy-camera fetch-model) or remote (SENDS PICTURES OF THE SCREEN to -activity-remote-url, and uses the local model if that fails); write -activity=MODE"))
	fs.DurationVar(&c.ActivityInterval, "activity-interval", 5*time.Second, usage("activity-interval", "How often to classify the screen"))
	fs.StringVar(&c.ActivityModel, "activity-model", activity.DefaultDir, usage("activity-model", "Directory with the model, as made by snoopy-camera fetch-model or import-model"))
	fs.StringVar(&c.ActivityLibrary, "activity-library", activity.DefaultLibrary, usage("activity-library", "ONNX Runtime library that runs the model"))
	fs.Var(Share{&c.ActivityLimits.Threshold}, "activity-threshold", usage("activity-threshold", "Least probability, `0-1`, of an activity; below it the screen counts as unknown (empty: what suits the model)"))
	fs.Var(Share{&c.ActivityLimits.Margin}, "activity-margin", usage("activity-margin", "Least distance, `0-1`, to the second most probable activity; below it the screen counts as unknown (empty: what suits the model)"))
	remoteFlags(fs, &c.ActivityRemote)
	fs.BoolVar(&c.Frames, "frames", true, usage("frames", "With -activity: save each picture of the screen that is classified as a JPEG in -frames-dir (not what it was classified as)"))
	fs.StringVar(&c.FramesDir, "frames-dir", "/var/lib/snoopy-camera/frames", usage("frames-dir", "Directory for those pictures"))
	fs.IntVar(&c.FramesDays, "frames-days", 30, usage("frames-days", "Delete them after this many days (0 keeps them); on a nearly full disk (-video-free-gb) the oldest go earlier"))
	fs.DurationVar(&c.ArchiveMaxClip, "archive-max-clip", time.Hour, usage("archive-max-clip", "Longest video that the archive gives out at once. The archive (saved video and frames by time) is only served if its own token is set, which is only an environment variable: "+EnvName(archiveToken)))
	fs.IntVar(&c.ArchiveClassifyLimit, "archive-classify-limit", 10, usage("archive-classify-limit", "How many saved frames a minute may be classified on request, which with -activity=remote costs money (0: none)"))
	fs.BoolVar(&c.ShowVersion, "version", false, "Print version information and exit")

	envErrs := fromEnv(fs, lookupEnv)

	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if c.ShowVersion {
		return c, nil
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if len(envErrs) > 0 {
		return c, fmt.Errorf("invalid environment: %s", strings.Join(envErrs, "; "))
	}
	if c.Password = *password; c.Password == "" {
		v, _ := lookupEnv(EnvName("password"))
		c.Password = strings.TrimSpace(v)
	}
	remoteCredentials(lookupEnv, &c.ActivityRemote)
	token, _ := lookupEnv(EnvName(archiveToken))
	c.ArchiveToken = strings.TrimSpace(token)
	if c.Name == "" {
		h, err := os.Hostname()
		if err != nil {
			return c, fmt.Errorf("host name: %w (set -name)", err)
		}
		c.Name, _, _ = strings.Cut(h, ".")
	}
	if idle = strings.TrimSpace(idle); idle != "none" {
		for _, p := range strings.Split(idle, ",") {
			p = strings.ToLower(strings.TrimSpace(p))
			if !slices.Contains(panels, p) {
				return c, fmt.Errorf("-idle-panels: %q is not one of %s", p, strings.Join(panels, ", "))
			}
			c.IdlePanels = append(c.IdlePanels, p)
		}
	}
	if err := (box{&c.Width, &c.Height}).Set(size); err != nil {
		return c, fmt.Errorf("-size %q: %w", size, err)
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	var errs []string
	if c.User == "" || c.Password == "" {
		errs = append(errs, fmt.Sprintf("-user and -password are required: set %s and %s", EnvName("user"), EnvName("password")))
	}
	if strings.ContainsAny(c.User, `:"\`) {
		errs = append(errs, `-user must not contain :, " or \`)
	}
	for name, p := range map[string]int{"-onvif-port": c.ONVIFPort, "-rtsp-port": c.RTSPPort} {
		if p < 1 || p > 65535 {
			errs = append(errs, name+" must be 1-65535")
		}
	}
	if c.ONVIFPort == c.RTSPPort {
		errs = append(errs, "-onvif-port and -rtsp-port must differ")
	}
	if c.Width < 320 || c.Width > 3840 || c.Height < 180 || c.Height > 2160 || c.Width%2 != 0 || c.Height%2 != 0 {
		errs = append(errs, "-size must be even and between 320x180 and 3840x2160")
	}
	if c.FPS < 1 || c.FPS > 30 {
		errs = append(errs, "-fps must be 1-30")
	}
	if c.Socket == "" {
		errs = append(errs, "-socket must not be empty")
	}
	if c.StaleAfter < 5*time.Second {
		errs = append(errs, "-stale-after must be at least 5s")
	}
	if !(c.MotionPercent > 0 && c.MotionPercent <= 100) {
		errs = append(errs, "-motion-percent must be above 0 and at most 100")
	}
	if c.MotionHold < time.Second {
		errs = append(errs, "-motion-hold must be at least 1s")
	}
	if c.Video && !filepath.IsAbs(c.VideoDir) {
		errs = append(errs, "-video-dir must be an absolute path")
	}
	if c.VideoSegment < time.Minute {
		errs = append(errs, "-video-segment must be at least 1m")
	}
	if c.VideoDays < 0 || c.VideoDays > 36500 || c.VideoFreeGB < 0 || c.VideoFreeGB > 1<<20 {
		errs = append(errs, "-video-days and -video-free-gb must not be negative")
	}
	if !filepath.IsAbs(c.FramesDir) {
		errs = append(errs, "-frames-dir must be an absolute path")
	}
	if c.FramesDays < 0 || c.FramesDays > 36500 {
		errs = append(errs, "-frames-days must not be negative")
	}
	if c.ArchiveToken != "" {
		if err := archive.CheckToken(c.ArchiveToken); err != nil {
			errs = append(errs, fmt.Sprintf("%s %v", EnvName(archiveToken), err))
		} else if c.ArchiveToken == c.Password {
			errs = append(errs, EnvName(archiveToken)+" must not be the same as "+EnvName("password"))
		}
	}
	if c.ArchiveMaxClip < time.Minute || c.ArchiveMaxClip > 24*time.Hour {
		errs = append(errs, "-archive-max-clip must be 1m-24h")
	}
	if c.ArchiveClassifyLimit < 0 || c.ArchiveClassifyLimit > 1000 {
		errs = append(errs, "-archive-classify-limit must be 0-1000")
	}
	if c.ActivityInterval < time.Second {
		errs = append(errs, "-activity-interval must be at least 1s")
	}
	if !filepath.IsAbs(c.ActivityModel) || !filepath.IsAbs(c.ActivityLibrary) {
		errs = append(errs, "-activity-model and -activity-library must be absolute paths")
	}
	errs = append(errs, checkRemote(c.ActivityRemote)...)
	if c.MAC != "" {
		m, err := net.ParseMAC(c.MAC)
		if err != nil || len(m) != 6 {
			errs = append(errs, "-mac must be a 48-bit MAC address")
		} else {
			c.MAC = m.String()
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// deviceID derives the camera's identity from the machine ID, which itself
// should not be shown on a network (machine-id(5)). It stays the same for
// as long as the installation does: a video recorder knows a camera by it.
func deviceID(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // fixed path
	if err != nil {
		return "", fmt.Errorf("machine ID: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if len(id) != 32 {
		return "", fmt.Errorf("machine ID in %s is not set", path)
	}
	mac := hmac.New(sha256.New, []byte(id))
	mac.Write([]byte("snoopy-camera"))
	var u uuid.UUID
	copy(u[:], mac.Sum(nil))
	u[6] = u[6]&0x0f | 0x80 // version 8, variant 1
	u[8] = u[8]&0x3f | 0x80
	return u.String(), nil
}
