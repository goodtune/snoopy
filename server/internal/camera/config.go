package camera

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"snoopy/internal/camera/activity"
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

	Activity         bool
	ActivityInterval time.Duration
	ActivityModel    string
	ActivityLibrary  string
	ActivityLimits   activity.Overrides // of what the model recommends

	ShowVersion bool

	machineID string // file with the machine ID
	stateDir  string // "": keep nothing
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
// status 2. The password never appears in the help text or in an error.
func ParseConfig(lookupEnv func(string) (string, bool), args []string, out io.Writer) (Config, error) {
	fs := flag.NewFlagSet("snoopy-camera", flag.ContinueOnError)
	fs.SetOutput(out)
	c := Config{machineID: "/etc/machine-id", stateDir: os.Getenv("STATE_DIRECTORY")}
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
	fs.BoolVar(&c.Activity, "activity", false, usage("activity", "Classify what is on the screen (gaming, terminal, web_browsing...) on this computer and count it in the metrics; needs a model: run snoopy-camera fetch-model"))
	fs.DurationVar(&c.ActivityInterval, "activity-interval", 5*time.Second, usage("activity-interval", "How often to classify the screen"))
	fs.StringVar(&c.ActivityModel, "activity-model", activity.DefaultDir, usage("activity-model", "Directory with the model, as made by snoopy-camera fetch-model or import-model"))
	fs.StringVar(&c.ActivityLibrary, "activity-library", activity.DefaultLibrary, usage("activity-library", "ONNX Runtime library that runs the model"))
	fs.Var(Share{&c.ActivityLimits.Threshold}, "activity-threshold", usage("activity-threshold", "Least probability, `0-1`, of an activity; below it the screen counts as unknown (empty: what suits the model)"))
	fs.Var(Share{&c.ActivityLimits.Margin}, "activity-margin", usage("activity-margin", "Least distance, `0-1`, to the second most probable activity; below it the screen counts as unknown (empty: what suits the model)"))
	fs.BoolVar(&c.ShowVersion, "version", false, "Print version information and exit")

	// Environment values become the flags' defaults, so -help shows what is
	// in effect, except for the password.
	var envErrs []string
	var envPassword string
	fs.VisitAll(func(f *flag.Flag) {
		v, ok := lookupEnv(EnvName(f.Name))
		if v = strings.TrimSpace(v); !ok || v == "" || f.Name == "version" {
			return
		}
		if f.Name == "password" {
			envPassword = v
			return
		}
		if f.Name == "discovery" || f.Name == "video" || f.Name == "activity" {
			switch strings.ToLower(v) {
			case "yes":
				v = "true"
			case "no":
				v = "false"
			}
		}
		if err := f.Value.Set(v); err != nil {
			envErrs = append(envErrs, fmt.Sprintf("%s=%q: %v", EnvName(f.Name), v, err))
			return
		}
		f.DefValue = f.Value.String()
	})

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
		c.Password = envPassword
	}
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
	w, h, ok := strings.Cut(strings.ToLower(size), "x")
	var errW, errH error
	c.Width, errW = strconv.Atoi(w)
	c.Height, errH = strconv.Atoi(h)
	if !ok || errW != nil || errH != nil {
		return c, fmt.Errorf("-size %q: must be WIDTHxHEIGHT, e.g. 1920x1080", size)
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
	if c.ActivityInterval < time.Second {
		errs = append(errs, "-activity-interval must be at least 1s")
	}
	if !filepath.IsAbs(c.ActivityModel) || !filepath.IsAbs(c.ActivityLibrary) {
		errs = append(errs, "-activity-model and -activity-library must be absolute paths")
	}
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
