package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"snoopy/internal/camera"
	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/modeldir"
	"snoopy/internal/camera/activity/remote"
	"snoopy/internal/envfile"
)

const modelUsage = `
Commands for activity classification (each has -help):
  snoopy-camera fetch-model               download and install the model
  snoopy-camera import-model [flags]      install another model, from files
  snoopy-camera activity-test PICTURE...  classify pictures with the installed model, or the remote one
`

// modelCommands are the administrator's commands for the model of the
// activity classification. They log nothing and send no telemetry: whoever
// runs them is looking at them.
type modelCommands struct {
	lookupEnv      func(string) (string, bool)
	stdout, stderr io.Writer
	engine         func(library string) modeldir.Engine
	supported      *modeldir.Package
	fetcher        *modeldir.Fetcher
}

func newModelCommands(lookupEnv func(string) (string, bool), stdout, stderr io.Writer) *modelCommands {
	return &modelCommands{
		lookupEnv: lookupEnv, stdout: stdout, stderr: stderr,
		engine:    func(l string) modeldir.Engine { return modeldir.Library(l) },
		supported: modeldir.TinyCLIP(), fetcher: modeldir.NewFetcher(),
	}
}

func (c *modelCommands) find(name string) func([]string) int {
	switch name {
	case "fetch-model":
		return c.fetch
	case "import-model":
		return c.importModel
	case "activity-test":
		return c.test
	}
	return nil
}

// flags returns a flag set and the two settings that the commands share with
// the service. Their defaults are the service's.
func (c *modelCommands) flags(name, text, dirFlag string) (fs *flag.FlagSet, dir, library *string) {
	fs = flag.NewFlagSet("snoopy-camera "+name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(c.stderr, "Usage: snoopy-camera %s\n\n%s\n\n", name, text)
		fs.PrintDefaults()
	}
	env := func(name, def string) string {
		if v, ok := c.lookupEnv(camera.EnvName(name)); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	dir = fs.String(dirFlag, env("activity-model", activity.DefaultDir), "model directory (env "+camera.EnvName("activity-model")+")")
	library = fs.String("library", env("activity-library", activity.DefaultLibrary), "ONNX Runtime library (env "+camera.EnvName("activity-library")+")")
	return fs, dir, library
}

func (c *modelCommands) say(format string, args ...any) {
	_, _ = fmt.Fprintf(c.stdout, format+"\n", args...)
}

// parse returns an exit status if the command ends here.
func (c *modelCommands) parse(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0, true
	} else if err != nil {
		return 2, true
	}
	return 0, false
}

func (c *modelCommands) misuse(format string, args ...any) int {
	_, _ = fmt.Fprintf(c.stderr, "snoopy-camera: "+format+"\n", args...)
	return 2
}

func (c *modelCommands) failed(err error) int {
	if errors.Is(err, context.Canceled) {
		err = errors.New("interrupted; nothing was changed")
	}
	if errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
		err = fmt.Errorf("%w (run it with sudo)", err)
	}
	_, _ = fmt.Fprintf(c.stderr, "snoopy-camera: %v\n", err)
	return 1
}

func (c *modelCommands) fetch(args []string) int {
	fs, dir, library := c.flags("fetch-model [flags]",
		"Downloads the supported model for activity classification over HTTPS, checks it and\n"+
			"installs it. Run it as root. After an upgrade, run it again if the camera says so.", "dir")
	force := fs.Bool("force", false, "fetch it even if it is installed, and replace any other model")
	check := fs.Bool("check", false, "only check the installed model (exit status 0 if it is usable, 1 if not)")
	offline := fs.String("offline", "", "take the files from this `directory` instead of downloading them")
	if rc, done := c.parse(fs, args); done {
		return rc
	}
	p := c.supported
	switch {
	case fs.NArg() > 0:
		return c.misuse("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	case !filepath.IsAbs(*dir) || !filepath.IsAbs(*library):
		return c.misuse("--dir and --library must be absolute paths")
	case *check && (*force || *offline != ""):
		return c.misuse("--check cannot be used with --force or --offline")
	}
	installed, err := modeldir.Check(*dir)
	if *check {
		if err != nil {
			return c.failed(err)
		}
		c.say("%s: %s, %s, works with this version", *dir, installed.Name, installed.Source)
		return 0
	}
	if !*force {
		if m, lerr := activity.LoadModel(*dir); lerr == nil && m.Source == activity.Imported {
			return c.failed(fmt.Errorf("%s has an imported model (%s); to replace it, use --force", *dir, m.Name))
		}
		if stale, ok := errors.AsType[*activity.StaleError](err); ok && stale.Source == activity.Imported {
			return c.failed(fmt.Errorf("%s has an imported model, for another version; import it again, or replace it with --force", *dir))
		}
		want := p.Spec("")
		if err == nil && installed.Repository == want.Repository && installed.Revision == want.Revision {
			c.say("%s is already installed in %s", installed.Name, *dir)
			return 0
		}
	}
	engine := c.engine(*library)
	version, err := engine.Version()
	if err != nil {
		return c.failed(fmt.Errorf("ONNX Runtime, which the snoopy packages install: %w", err))
	}

	c.say("%s\n  Licence:  %s, %s\n            %s", p.Title, p.Spec("").License, p.Copyright, p.LicenseAt)
	c.say("  From:     %s", p.Page)
	for _, f := range p.Files {
		c.say("            %s%s (%s)", p.Base, f.Path, megabytes(f.Size))
	}
	if *offline == "" {
		c.say("  Download: %s", megabytes(p.Size()))
	} else {
		c.say("  Offline:  using the files in %s", *offline)
	}
	c.say("  To:       %s", *dir)
	c.say("  Runs on:  ONNX Runtime %s", version)
	c.fetcher.Progress = c.progress()
	start := time.Now()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := c.fetcher.Fetch(ctx, engine, *dir, *offline, "snoopy-camera "+buildVersion(), p, c.say); err != nil {
		return c.failed(err)
	}
	c.say("installed in %v", time.Since(start).Round(time.Second/10))
	c.next(*dir)
	return 0
}

// next says how to use what was installed.
func (c *modelCommands) next(dir string) {
	c.say("\nTo use it, set this in /etc/snoopy/camera.conf and restart snoopy-camera.service:\n  %s=local", camera.EnvName("activity"))
	if dir != activity.DefaultDir {
		c.say("  %s=%s", camera.EnvName("activity-model"), dir)
	}
}

func megabytes(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/1e6) }

// progress returns what shows a download's progress, or nil if nobody is
// watching a terminal.
func (c *modelCommands) progress() func(string, int64, int64) {
	f, ok := c.stderr.(*os.File)
	if !ok {
		return nil
	}
	if _, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS); err != nil {
		return nil
	}
	var last time.Time
	return func(name string, done, size int64) {
		if done < size && time.Since(last) < 200*time.Millisecond {
			return
		}
		last = time.Now()
		end := ""
		if done == size {
			end = "\n"
		}
		_, _ = fmt.Fprintf(f, "\r  %-16s %3d%% of %s %s", name, done*100/size, megabytes(size), end)
	}
}

// triple is a flag for three numbers, one for each colour.
type triple struct{ p **[3]float32 }

func (triple) String() string { return "" }

func (t triple) Set(s string) error {
	parts := strings.Split(s, ",")
	if len(parts) != 3 {
		return errors.New("must be three numbers, such as 0.5,0.5,0.5")
	}
	var v [3]float32
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return errors.New("must be three numbers, such as 0.5,0.5,0.5")
		}
		v[i] = float32(f)
	}
	*t.p = &v
	return nil
}

func (c *modelCommands) importModel(args []string) int {
	fs, dir, library := c.flags("import-model --name NAME --vision FILE --text FILE --tokenizer FILE --preprocessor FILE [flags]",
		"Installs a CLIP-family model for activity classification from files that you have. It\n"+
			"connects to nothing. Whether the model's licence allows your use is for you to check.\n"+
			"Run it as root.", "dir")
	s := modeldir.Spec{Source: activity.Imported, Generator: "snoopy-camera " + buildVersion()}
	fs.StringVar(&s.Name, "name", "", "what to call the model (required)")
	fs.StringVar(&s.License, "license", "", "the model's licence, as a note")
	fs.StringVar(&s.Vision, "vision", "", "image encoder, an ONNX `file` (required)")
	fs.StringVar(&s.Text, "text", "", "text encoder, an ONNX `file`; may be the same one if it has both (required)")
	fs.StringVar(&s.Tokenizer, "tokenizer", "", "tokenizer.json, or a directory with vocab.json and merges.txt (required)")
	fs.StringVar(&s.Preprocessor, "preprocessor", "", "preprocessor_config.json; without it, the next five say how the model wants its pictures")
	fs.IntVar(&s.Size, "size", 0, "side of the square picture, in `pixels`")
	fs.StringVar(&s.Interpolation, "interp", "", activity.Bilinear+" or "+activity.Bicubic)
	fs.StringVar(&s.Crop, "crop", "", activity.Center+" (cut out the middle; the default) or "+activity.Squash+" (resize all of it to a square)")
	fs.Var(triple{&s.Mean}, "mean", "what is subtracted from each channel, as `r,g,b`")
	fs.Var(triple{&s.Std}, "std", "what each channel is divided by then, as `r,g,b`")
	fs.Float64Var(&s.LogitScale, "logit-scale", 100, "the scale that the model was trained to (the exponential of its logit_scale)")
	fs.IntVar(&s.Context, "context-length", 0, "tokens that the text encoder takes (0: as in the file, or 77)")
	fs.Int64Var(&s.Pad, "pad-id", 0, "token that fills up short texts; 0 is right for models trained with OpenCLIP")
	fs.StringVar(&s.VisionInput, "vision-input", "", "`name` of the image encoder's input, if it is not found")
	fs.StringVar(&s.VisionOutput, "vision-output", "", "`name` of its output")
	fs.StringVar(&s.TextInput, "text-input", "", "`name` of the text encoder's input")
	fs.StringVar(&s.TextOutput, "text-output", "", "`name` of its output")
	fs.Var(camera.Share{P: &s.Threshold}, "threshold", fmt.Sprintf("least probability, `0-1`, of an activity that suits the model (default %v)", activity.DefaultLimits.Threshold))
	fs.Var(camera.Share{P: &s.Margin}, "margin", fmt.Sprintf("least distance, `0-1`, to the second most probable one that suits the model (default %v)", activity.DefaultLimits.Margin))
	if rc, done := c.parse(fs, args); done {
		return rc
	}
	switch {
	case fs.NArg() > 0:
		return c.misuse("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	case s.Name == "" || s.Vision == "" || s.Text == "" || s.Tokenizer == "":
		return c.misuse("--name, --vision, --text and --tokenizer are required")
	case !filepath.IsAbs(*dir) || !filepath.IsAbs(*library):
		return c.misuse("--dir and --library must be absolute paths")
	case !slices.Contains([]string{"", activity.Bilinear, activity.Bicubic}, s.Interpolation):
		return c.misuse("--interp must be %s or %s", activity.Bilinear, activity.Bicubic)
	case !slices.Contains([]string{"", activity.Center, activity.Squash}, s.Crop):
		return c.misuse("--crop must be %s or %s", activity.Center, activity.Squash)
	case s.Preprocessor == "" && (s.Interpolation == "" || s.Mean == nil || s.Std == nil):
		return c.misuse("give --preprocessor, or --interp, --mean and --std")
	}
	engine := c.engine(*library)
	version, err := engine.Version()
	if err != nil {
		return c.failed(fmt.Errorf("ONNX Runtime, which the snoopy packages install: %w", err))
	}
	c.say("importing %s with ONNX Runtime %s", s.Name, version)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := modeldir.Import(ctx, engine, *dir, s, c.say); err != nil {
		return c.failed(err)
	}
	m, err := modeldir.Check(*dir)
	if err != nil {
		return c.failed(err)
	}
	c.say("installed in %s", *dir)
	c.say("  Pictures: %d x %d, %s, %s, mean %v, std %v", m.Size, m.Size, m.Interpolation, m.Crop, m.Mean, m.Std)
	c.say("  Texts:    %d tokens, filled up with %d, lower case: %v", m.Text.Context, m.Text.Pad, m.Text.LowerCase)
	c.say("  Scale:    %v", m.LogitScale)
	for _, f := range m.Files {
		c.say("  %s  %s", f.SHA256, f.Name)
	}
	c.say("\nCheck it with a few screenshots: snoopy-camera activity-test PICTURE...")
	c.next(*dir)
	return 0
}

func (c *modelCommands) test(args []string) int {
	fs, dir, library := c.flags("activity-test [flags] PICTURE...",
		"Classifies pictures (JPEG or PNG), such as screenshots, with the installed model, as the\n"+
			"camera would. Nothing is stored or sent, except with --remote: that SENDS THE PICTURES to\n"+
			"the remote model in the camera's settings, once each, and costs what it charges.", "model")
	var o activity.Overrides
	fs.Var(camera.Share{P: &o.Threshold}, "threshold", "least probability, `0-1`, of an activity (default: what suits the model)")
	fs.Var(camera.Share{P: &o.Margin}, "margin", "least distance, `0-1`, to the second most probable one (default: what suits the model)")
	useRemote := fs.Bool("remote", false, "send the pictures to the remote model instead (run it with sudo, to read the key)")
	config := fs.String("config", cameraConf, "with --remote: `file` with the camera's settings; those in the environment take precedence")
	if rc, done := c.parse(fs, args); done {
		return rc
	}
	if fs.NArg() == 0 {
		return c.misuse("name one or more pictures")
	}
	if *useRemote {
		return c.testRemote(*config, fs.Args())
	}
	cl, info, err := activity.Open(*library, *dir, o)
	if err != nil {
		return c.failed(fmt.Errorf("the model in %s: %w", *dir, err))
	}
	defer func() { _ = cl.Close() }()
	c.say("%s, threshold %v, margin %v", info.Model, info.Limits.Threshold, info.Limits.Margin)
	rc := 0
	for _, p := range fs.Args() {
		r, err := classifyFile(context.Background(), cl, p)
		if err != nil {
			rc = c.failed(fmt.Errorf("%s: %w", p, err))
			continue
		}
		c.say("\n%s: %s (probability %.2f, margin %.2f, %v)", p, r.Activity, r.Score, r.Margin, r.Inference.Round(time.Millisecond/10))
		order := make([]int, len(r.Scores))
		for i := range order {
			order[i] = i
		}
		slices.SortStableFunc(order, func(a, b int) int {
			if r.Scores[a] > r.Scores[b] {
				return -1
			}
			return 1
		})
		for _, i := range order {
			c.say("  %-22s %.3f", activity.Activities[i], r.Scores[i])
		}
	}
	return rc
}

// cameraConf has the service's settings (EnvironmentFile= in its unit).
const cameraConf = "/etc/snoopy/camera.conf"

// testRemote asks the remote model as the camera would, without a local one
// to hide what goes wrong.
func (c *modelCommands) testRemote(config string, pictures []string) int {
	settings, err := envfile.ParseFile(config)
	if err != nil && (config != cameraConf || !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission)) {
		return c.failed(err)
	}
	unreadable := errors.Is(err, os.ErrPermission)
	cfg, err := camera.RemoteFromEnv(func(k string) (string, bool) {
		if v, ok := c.lookupEnv(k); ok && strings.TrimSpace(v) != "" {
			return v, true
		}
		v, ok := settings[k]
		return v, ok
	})
	if err != nil {
		return c.misuse("%v", err)
	}
	if !cfg.HasCredential() {
		if unreadable {
			return c.failed(fmt.Errorf("the key is in %s, which only root can read (run it with sudo)", config))
		}
		return c.failed(fmt.Errorf("there is no key: set %s in %s", camera.EnvName("activity-remote-key"), config))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var (
		x    remote.Exchange
		said string
	)
	cl := remote.New(cfg, remote.Options{
		Begin: func(ctx context.Context) (context.Context, func(remote.Exchange)) {
			return ctx, func(now remote.Exchange) { x = now }
		},
		Explain: func(s string) { said = s },
	})
	defer func() { _ = cl.Close() }()
	c.say("%s at %s, pictures of at most %dx%d", cfg.Model, cfg.Host(), cfg.Width, cfg.Height)
	rc := 0
	for _, p := range pictures {
		if ctx.Err() != nil {
			return c.failed(errors.New("interrupted"))
		}
		x = remote.Exchange{}
		r, err := classifyFile(ctx, cl, p)
		if err != nil {
			if e, ok := errors.AsType[*remote.Error](err); ok && e.Detail != "" {
				err = fmt.Errorf("%w\n  %s", err, e.Detail)
			}
			rc = c.failed(fmt.Errorf("%s: %w", p, err))
			continue
		}
		sure := ""
		if cfg.Confidence != nil {
			sure = fmt.Sprintf("confidence %.2f, ", r.Score)
		}
		c.say("%s: %s (%s%v, sent as %dx%d, %d input and %d output tokens)", p, r.Names(), sure,
			r.Inference.Round(time.Millisecond), x.Picture.X, x.Picture.Y, x.InputTokens, x.OutputTokens)
		c.say("  %s", said)
	}
	return rc
}

func classifyFile(ctx context.Context, cl activity.Classifier, path string) (activity.Result, error) {
	b, err := os.ReadFile(path) //nolint:gosec // named on the command line
	if err != nil {
		return activity.Result{}, err
	}
	m, err := activity.DecodePicture(b)
	if err != nil {
		return activity.Result{}, err
	}
	f, err := activity.FrameOf(m)
	if err != nil {
		return activity.Result{}, err
	}
	return cl.Classify(ctx, f)
}
