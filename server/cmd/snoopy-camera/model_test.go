package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/activitytest"
	"snoopy/internal/camera/activity/modeldir"
	"snoopy/internal/camera/activity/remote/remotetest"
)

// admin runs the commands with a model and an engine for tests. The model's
// files are in files; nothing is ever downloaded.
type admin struct {
	t          *testing.T
	engine     *activitytest.Engine
	files, dir string
	pkg        *modeldir.Package
	env        map[string]string
	out, err   bytes.Buffer
}

func newAdmin(t *testing.T) *admin {
	a := &admin{t: t, engine: new(activitytest.Engine), files: t.TempDir(), dir: filepath.Join(t.TempDir(), "model")}
	a.env = map[string]string{"SNOOPY_CAMERA_ACTIVITY_MODEL": a.dir}
	n := activitytest.Usual
	a.pkg = &modeldir.Package{Title: "Small", Copyright: "Copyright (c) Nobody", LicenseAt: "https://example.com/licence", Base: "https://blocked.invalid/", Page: "https://example.com/small",
		Spec: func(dir string) modeldir.Spec {
			model := filepath.Join(dir, "model.onnx")
			return modeldir.Spec{Name: "small", License: "MIT", LicenseText: []byte("x\n"), Source: activity.Fetched, Repository: "r", Revision: "1",
				Vision: model, Text: model, Tokenizer: filepath.Join(dir, "tokenizer.json"),
				Size: 32, Interpolation: activity.Bicubic, Mean: &[3]float32{}, Std: &[3]float32{1, 1, 1}, LogitScale: 50}
		}}
	for name, b := range map[string][]byte{
		"model.onnx":     activitytest.Model(activitytest.Vision(n, 32), activitytest.Text(n, 77)),
		"tokenizer.json": activitytest.Tokenizer(false),
	} {
		if err := os.WriteFile(filepath.Join(a.files, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		a.pkg.Files = append(a.pkg.Files, modeldir.Remote{Path: name, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
	}
	return a
}

func (a *admin) run(want int, args ...string) string {
	a.t.Helper()
	a.out.Reset()
	a.err.Reset()
	c := newModelCommands(func(k string) (string, bool) { v, ok := a.env[k]; return v, ok }, &a.out, &a.err)
	c.engine = func(string) modeldir.Engine { return a.engine }
	c.supported = a.pkg
	if got := c.find(args[0])(args[1:]); got != want {
		a.t.Errorf("%v: exit status %d, want %d\n%s%s", args, got, want, a.out.String(), a.err.String())
	}
	return a.out.String() + a.err.String()
}

func (a *admin) expect(got string, want ...string) {
	a.t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			a.t.Errorf("no %q in:\n%s", w, got)
		}
	}
}

func TestFetchModel(t *testing.T) {
	a := newAdmin(t)
	a.expect(a.run(1, "fetch-model", "--check"), "no such file")
	a.expect(a.run(0, "fetch-model", "--offline", a.files), "MIT, Copyright (c) Nobody", "https://example.com/licence", "https://blocked.invalid/model.onnx", a.dir, "SNOOPY_CAMERA_ACTIVITY=local", "SNOOPY_CAMERA_ACTIVITY_MODEL="+a.dir)
	a.expect(a.run(0, "fetch-model", "--check"), "small", "works with this version")
	// It is there: nothing to do, unless asked to.
	a.engine.Runs = 0
	a.expect(a.run(0, "fetch-model"), "already installed")
	if a.engine.Runs != 0 {
		t.Error("it was made again")
	}
	a.run(0, "fetch-model", "--force", "--offline", a.files)
	if a.engine.Runs != 1 {
		t.Error("--force did nothing")
	}
	// A newer revision is fetched.
	spec := a.pkg.Spec
	a.pkg.Spec = func(d string) modeldir.Spec { s := spec(d); s.Revision = "2"; return s }
	a.run(0, "fetch-model", "--offline", a.files)
	if a.engine.Runs != 2 {
		t.Error("the new revision was not fetched")
	}
	// Broken files are noticed, and replaced without --force.
	if err := os.WriteFile(filepath.Join(a.dir, "image_encoder.onnx"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a.expect(a.run(1, "fetch-model", "--check"), "SHA-256")
	a.run(0, "fetch-model", "--offline", a.files)
	a.run(0, "fetch-model", "--check")
}

func TestFetchModelRefuses(t *testing.T) {
	a := newAdmin(t)
	for _, args := range [][]string{
		{"extra"}, {"--nonsense"}, {"--dir", "relative"}, {"--check", "--force"}, {"--check", "--offline", "x"},
	} {
		a.run(2, append([]string{"fetch-model"}, args...)...)
	}
	a.run(0, "fetch-model", "--help")
	// Without the library nothing is downloaded.
	a.engine.Missing = errors.New("library is gone")
	a.expect(a.run(1, "fetch-model"), "library is gone")
	if _, err := os.Stat(a.dir); err == nil {
		t.Error("something was installed")
	}
}

func (a *admin) importArgs(more ...string) []string {
	model := filepath.Join(a.files, "model.onnx")
	return append([]string{"import-model", "--name", "mine", "--vision", model, "--text", model, "--tokenizer", filepath.Join(a.files, "tokenizer.json")}, more...)
}

func TestImportModel(t *testing.T) {
	a := newAdmin(t)
	pictures := []string{"--interp", "bicubic", "--mean", "0.5, 0.5,0.5", "--std", "0.25,0.25,0.25"}
	for _, args := range [][]string{
		{}, {"--mean", "1,2"}, append(pictures, "--interp", "nearest"), append(pictures, "--crop", "left"),
		append(pictures, "--threshold", "2"), append(pictures, "extra"), append(pictures, "--name", ""), append(pictures, "--dir", "x"),
	} {
		a.run(2, a.importArgs(args...)...)
	}
	a.expect(a.run(1, a.importArgs(append(pictures, "--vision-input", "x")...)...), "pixel_values")
	a.expect(a.run(0, a.importArgs(append(pictures, "--threshold", "0.4", "--margin", "0", "--logit-scale", "70", "--pad-id", "3")...)...), "32 x 32", "filled up with 3", "activity-test")
	m, err := activity.LoadModel(a.dir)
	if err != nil || m.Name != "mine" || *m.Threshold != 0.4 || *m.Margin != 0 || m.LogitScale != 70 || m.Std[1] != 0.25 || m.Mean[2] != 0.5 {
		t.Errorf("%+v, %v", m, err)
	}
	// The administrator's own model is not replaced by accident.
	a.expect(a.run(1, "fetch-model", "--offline", a.files), "--force", "mine")
	a.run(0, "fetch-model", "--check")
	a.run(0, "fetch-model", "--force", "--offline", a.files)
}

func TestActivityTestNeedsPicturesAndAModel(t *testing.T) {
	a := newAdmin(t)
	a.run(2, "activity-test")
	a.run(2, "activity-test", "--threshold", "x", "a.png")
	a.run(1, "activity-test", "a.png")
}

func TestRemoteActivityTest(t *testing.T) {
	a := newAdmin(t)
	s := remotetest.New(t, remotetest.Activity("gaming"))
	dir := t.TempDir()
	picture, conf := filepath.Join(dir, "a.png"), filepath.Join(dir, "camera.conf")
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 1000, 1000))); err != nil {
		t.Fatal(err)
	}
	settings := "SNOOPY_CAMERA_ACTIVITY_REMOTE_URL=" + s.URL + "\nSNOOPY_CAMERA_ACTIVITY_REMOTE_SIZE=640x360\nSNOOPY_CAMERA_ACTIVITY_REMOTE_KEY=\"" + remotetest.Key + "\"\n"
	for name, content := range map[string]string{picture: b.String(), conf: settings} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	test := func(want int, args ...string) string {
		t.Helper()
		out := a.run(want, append([]string{"activity-test", "--remote", "--config", conf}, args...)...)
		if strings.Contains(out, remotetest.Key) || strings.Contains(out, "other-key") {
			t.Errorf("the key is shown: %s", out)
		}
		return out
	}
	a.expect(test(0, picture), "claude-haiku-5-5 at 127.0.0.1:", "a.png: gaming (", "sent as 360x360, 1500 input and 12 output tokens")
	a.expect(test(1, filepath.Join(dir, "none.png"), picture), "no such file", "a.png: gaming")
	s.Set(remotetest.Activity("coding", "gaming"))
	a.expect(test(0, picture), "a.png: software_development + gaming (",
		"\n  layout=side_by_side terminal_shows_code=false model=[coding gaming] -> software_development + gaming\n")
	s.Set(remotetest.Answer("overlapping", false, "gaming", "shell_commands"))
	a.expect(test(0, picture), "a.png: gaming (", "\n  layout=overlapping terminal_shows_code=false model=[gaming shell_commands] -> gaming\n")
	s.Set(remotetest.Answer("single", true, "shell_commands"))
	a.expect(test(0, picture), "a.png: software_development (", "\n  layout=single terminal_shows_code=true model=[shell_commands] -> software_development\n")
	s.Set(remotetest.Status(400, "no thinking here"))
	a.expect(test(1, picture), "HTTP status 400", "no thinking here")
	// The environment comes first.
	a.env["SNOOPY_CAMERA_ACTIVITY_REMOTE_KEY"] = "other-key"
	a.expect(test(1, picture), "HTTP status 401", "check the key")
	a.env["SNOOPY_CAMERA_ACTIVITY_REMOTE_SIZE"] = "1x1"
	test(2, picture)
	a.env = map[string]string{}
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a.expect(test(1, picture), "there is no key")
	a.run(1, "activity-test", "--remote", "--config", filepath.Join(dir, "none"), picture)
}

func TestCommandsAreFound(t *testing.T) {
	var out, errOut bytes.Buffer
	none := func(string) (string, bool) { return "", false }
	for _, c := range []string{"fetch-model", "import-model", "activity-test"} {
		if rc := realMain([]string{c, "-help"}, none, &out, &errOut); rc != 0 {
			t.Errorf("%s: %d", c, rc)
		}
	}
	errOut.Reset()
	if rc := realMain([]string{"-help"}, none, &out, &errOut); rc != 0 || !strings.Contains(errOut.String(), "fetch-model") {
		t.Errorf("-help: %d\n%s", rc, errOut.String())
	}
	if rc := realMain([]string{"fetch"}, none, &out, &errOut); rc != 2 {
		t.Errorf("an unknown command: %d", rc)
	}
}
