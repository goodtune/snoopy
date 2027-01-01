package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func lookupMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func rootFile(values map[string]string) managedFile {
	return managedFile{path: "/etc/snoopy/snoopy.conf", values: values, uid: 0, mode: 0o644}
}

func TestResolveConfigManagedWins(t *testing.T) {
	mf := rootFile(map[string]string{
		"SNOOPY_MANAGED":       "Yes",
		"SNOOPY_OUT":           "/srv/snoopy",
		"SNOOPY_SEGMENT":       "10m",
		"SNOOPY_STALL_TIMEOUT": "2m",
	})
	env := map[string]string{
		// systemd loaded the managed file into the environment too.
		"SNOOPY_MANAGED": "Yes",
		"SNOOPY_SEGMENT": "10m",
		// ~/.config/snoopy/snoopy.conf overrides: must be ignored.
		"SNOOPY_OUT":          "/home/kid/tmp",
		"SNOOPY_TEMPLATE":     "mine-%d.webm",
		"SNOOPY_PAUSE":        "",               // empty counts as unset
		"SNOOPY_HEALTH_CHECK": "not-a-duration", // ignored, so not an error
	}
	res, err := resolveConfig(mf, lookupMap(env), []string{"-segment", "1h"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.managed {
		t.Fatal("managed = false, want true")
	}
	o := res.opts
	if o.outDir != "/srv/snoopy" || o.segment != 10*time.Minute || o.stallTimeout != 2*time.Minute {
		t.Errorf("file values not applied: %+v", o)
	}
	if o.healthCheck != 15*time.Second || o.pause != time.Second {
		t.Errorf("built-in defaults not applied: %+v", o)
	}
	want := []string{"-segment", "SNOOPY_HEALTH_CHECK", "SNOOPY_OUT", "SNOOPY_TEMPLATE"}
	if !reflect.DeepEqual(res.ignored, want) {
		t.Errorf("ignored = %v, want %v", res.ignored, want)
	}
	if len(res.warnings) != 0 {
		t.Errorf("warnings = %v, want none", res.warnings)
	}
}

func TestResolveConfigManagedNotTrusted(t *testing.T) {
	values := map[string]string{"SNOOPY_MANAGED": "1", "SNOOPY_OUT": "/srv/snoopy"}
	env := map[string]string{"SNOOPY_OUT": "/home/kid/tmp"}
	for name, mf := range map[string]managedFile{
		"group-writable": {path: "/etc/snoopy/snoopy.conf", values: values, uid: 0, mode: 0o664},
		"world-writable": {path: "/etc/snoopy/snoopy.conf", values: values, uid: 0, mode: 0o646},
		"not root":       {path: "/etc/snoopy/snoopy.conf", values: values, uid: 1000, mode: 0o644},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := resolveConfig(mf, lookupMap(env), nil, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			if res.managed {
				t.Error("managed = true, want false")
			}
			if len(res.warnings) != 1 || !strings.Contains(res.warnings[0], "running unmanaged") {
				t.Errorf("warnings = %v, want one 'running unmanaged' warning", res.warnings)
			}
			if res.opts.outDir != "/home/kid/tmp" {
				t.Errorf("outDir = %q, want env value (unmanaged precedence)", res.opts.outDir)
			}
		})
	}
}

func TestResolveConfigUnmanaged(t *testing.T) {
	env := map[string]string{"SNOOPY_OUT": "/home/me/rec", "SNOOPY_SEGMENT": "5m", "SNOOPY_PAUSE": "3s"}
	for name, mf := range map[string]managedFile{
		"no file":      {path: "/etc/snoopy/snoopy.conf"},
		"managed off":  rootFile(map[string]string{"SNOOPY_MANAGED": "0", "SNOOPY_OUT": "/srv"}),
		"managed no":   rootFile(map[string]string{"SNOOPY_MANAGED": "no"}),
		"key absent":   rootFile(map[string]string{"SNOOPY_OUT": "/srv"}),
		"empty switch": rootFile(map[string]string{"SNOOPY_MANAGED": ""}),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := resolveConfig(mf, lookupMap(env), []string{"-pause", "4s"}, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			if res.managed || len(res.ignored) != 0 || len(res.warnings) != 0 {
				t.Errorf("res = %+v, want plain unmanaged", res)
			}
			o := res.opts
			if o.outDir != "/home/me/rec" || o.segment != 5*time.Minute || o.pause != 4*time.Second || o.stallTimeout != 5*time.Minute {
				t.Errorf("flag > env > default not honoured: %+v", o)
			}
		})
	}
}

func TestResolveConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		mf   managedFile
		env  map[string]string
		args []string
		want string
	}{
		{"invalid managed value", rootFile(map[string]string{"SNOOPY_MANAGED": "1", "SNOOPY_SEGMENT": "soon"}), nil, nil, `/etc/snoopy/snoopy.conf: SNOOPY_SEGMENT="soon"`},
		{"invalid switch", rootFile(map[string]string{"SNOOPY_MANAGED": "maybe"}), nil, nil, `SNOOPY_MANAGED="maybe"`},
		{"invalid env", managedFile{}, map[string]string{"SNOOPY_STALL_TIMEOUT": "x"}, nil, "invalid environment"},
		{"negative stall timeout", managedFile{}, map[string]string{"SNOOPY_STALL_TIMEOUT": "-1m"}, nil, "-stall-timeout"},
		{"unparsable file", managedFile{path: "/etc/snoopy/snoopy.conf", err: errors.New("line 3: missing '='")}, nil, nil, "line 3"},
		{"bad flag", managedFile{}, nil, []string{"-nope"}, "-nope"},
		{"stray argument", managedFile{}, nil, []string{"extra"}, "unexpected arguments"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := resolveConfig(tt.mf, lookupMap(tt.env), tt.args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
			if errors.Is(err, flag.ErrHelp) {
				t.Fatal("unexpected ErrHelp")
			}
		})
	}
}

func TestResolveConfigUnreadableFileWarns(t *testing.T) {
	mf := managedFile{path: "/etc/snoopy/snoopy.conf", err: os.ErrPermission}
	res, err := resolveConfig(mf, lookupMap(nil), nil, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if res.managed || len(res.warnings) != 1 {
		t.Errorf("res = %+v, want unmanaged with one warning", res)
	}
}

func TestResolveConfigVersionAndHelp(t *testing.T) {
	bad := rootFile(map[string]string{"SNOOPY_MANAGED": "1", "SNOOPY_SEGMENT": "soon"})

	res, err := resolveConfig(bad, lookupMap(nil), []string{"-version"}, &bytes.Buffer{})
	if err != nil || !res.showVersion {
		t.Errorf("-version: res.showVersion=%v err=%v; want true, nil", res.showVersion, err)
	}

	var out bytes.Buffer
	_, err = resolveConfig(rootFile(map[string]string{"SNOOPY_MANAGED": "1", "SNOOPY_SEGMENT": "10m"}), lookupMap(nil), []string{"-help"}, &out)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-help: err = %v, want flag.ErrHelp", err)
	}
	for _, want := range []string{"managed by /etc/snoopy/snoopy.conf", "-stall-timeout", "SNOOPY_STALL_TIMEOUT", "10m0s"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestLoadManagedFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing", func(t *testing.T) {
		mf := loadManagedFile(filepath.Join(dir, "nope.conf"))
		if mf.values != nil || mf.err != nil {
			t.Errorf("mf = %+v, want empty", mf)
		}
	})

	t.Run("parsed with owner and mode", func(t *testing.T) {
		p := filepath.Join(dir, "snoopy.conf")
		content := "# managed\nSNOOPY_MANAGED=1\n; comment\n\nSNOOPY_OUT=\"/srv/snoopy\"\n"
		if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o640); err != nil {
			t.Fatal(err)
		}
		mf := loadManagedFile(p)
		if mf.err != nil {
			t.Fatal(mf.err)
		}
		if mf.values["SNOOPY_MANAGED"] != "1" || mf.values["SNOOPY_OUT"] != "/srv/snoopy" {
			t.Errorf("values = %v", mf.values)
		}
		if mf.mode.Perm() != 0o640 || !mf.mode.IsRegular() {
			t.Errorf("mode = %v, want regular 0640", mf.mode)
		}
		if mf.uid != uint32(os.Getuid()) {
			t.Errorf("uid = %d, want %d", mf.uid, os.Getuid())
		}
	})

	t.Run("unparsable", func(t *testing.T) {
		p := filepath.Join(dir, "bad.conf")
		if err := os.WriteFile(p, []byte("SNOOPY_MANAGED=1\nbogus line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if mf := loadManagedFile(p); mf.err == nil || mf.values != nil {
			t.Errorf("mf = %+v, want parse error", mf)
		}
	})
}

// TestParseManagedSwitchTable pins the SNOOPY_MANAGED truth table. The
// attestor's recorder check (internal/attest/checks.go, managedSwitchOn)
// has the same table in TestManagedSwitchOnAgreesWithRecorder; change both.
func TestParseManagedSwitchTable(t *testing.T) {
	on := []string{"1", "true", "yes", "TRUE", "Yes", " 1 "}
	off := []string{"", "0", "false", "no", "FALSE", " no "}
	invalid := []string{"on", "y", "2", "enabled"}
	for _, v := range on {
		if got, err := parseManagedSwitch(v); err != nil || !got {
			t.Errorf("parseManagedSwitch(%q) = %v, %v; want true, nil", v, got, err)
		}
	}
	for _, v := range off {
		if got, err := parseManagedSwitch(v); err != nil || got {
			t.Errorf("parseManagedSwitch(%q) = %v, %v; want false, nil", v, got, err)
		}
	}
	for _, v := range invalid {
		if _, err := parseManagedSwitch(v); err == nil {
			t.Errorf("parseManagedSwitch(%q): want error", v)
		}
	}
}

func TestCameraSocket(t *testing.T) {
	for in, want := range map[string]string{"": "/run/snoopy-camera/frames.sock", "none": "", "/tmp/s": "/tmp/s"} {
		lookup := func(k string) (string, bool) { return in, k == "SNOOPY_CAMERA_SOCKET" }
		res, err := resolveConfig(managedFile{}, lookup, nil, io.Discard)
		if err != nil || res.opts.cameraSocket != want {
			t.Errorf("%q: %q, %v; want %q", in, res.opts.cameraSocket, err, want)
		}
	}
}

func TestEnvDefaultsBool(t *testing.T) {
	vars := map[string]string{
		"SNOOPY_A": "1", "SNOOPY_B": "TRUE", "SNOOPY_C": " yes ",
		"SNOOPY_D": "0", "SNOOPY_E": "false", "SNOOPY_F": "No",
		"SNOOPY_G": "", "SNOOPY_H": "maybe",
	}
	env := newEnvDefaults(lookupMap(vars))
	for name, want := range map[string]bool{"a": true, "b": true, "c": true, "d": false, "e": false, "f": false} {
		if got := env.bool(name, !want); got != want {
			t.Errorf("bool(%q) = %v, want %v", name, got, want)
		}
	}
	if !env.bool("g", true) || env.bool("g", false) {
		t.Error("empty value must fall back to the default")
	}
	if !env.bool("unset", true) {
		t.Error("unset value must fall back to the default")
	}
	if err := env.err(); err != nil {
		t.Fatalf("err() = %v, want nil", err)
	}
	if env.bool("h", true) != true {
		t.Error("invalid value must fall back to the default")
	}
	if err := env.err(); err == nil || !strings.Contains(err.Error(), `SNOOPY_H="maybe"`) {
		t.Errorf("err() = %v, want it to name SNOOPY_H", err)
	}
}

// before070 is every setting that 0.7.0 removed, with values from real
// configurations and some that were never valid.
var before070 = map[string]string{
	"SNOOPY_ADDR":             "0.0.0.0",
	"SNOOPY_PORT":             "no-port",
	"SNOOPY_IMAGE_INTERVAL":   "often",
	"SNOOPY_IMAGE_CACHE_SIZE": "100",
	"SNOOPY_RTSP":             "1",
	"SNOOPY_RTSP_ADDR":        "0.0.0.0",
	"SNOOPY_RTSP_PORT":        "8554",
	"SNOOPY_RTSP_CODEC":       "h265",
	"SNOOPY_RTSP_USER":        "viewer-name", // without a password this was an error
	"SNOOPY_RTSP_PASSWORD":    "s3cret",
	"SNOOPY_RTSP_MAX_HEIGHT":  "-1",
}

// An upgraded desktop must go on recording with the configuration it has.
func TestRemovedSettingsAreIgnoredWithOneWarning(t *testing.T) {
	if len(before070) != len(removedFlags) {
		t.Fatalf("%d removed settings tested, want %d", len(before070), len(removedFlags))
	}
	with := func(more map[string]string) map[string]string {
		m := maps.Clone(before070)
		maps.Copy(m, more)
		return m
	}
	var flags []string
	for _, name := range removedFlags {
		if name == "rtsp" {
			flags = append(flags, "-rtsp") // took no value
			continue
		}
		flags = append(flags, "-"+name, before070[envName(name)])
	}
	flags = append(flags, "-out", "/flag") // still understood after them
	managed := with(map[string]string{"SNOOPY_MANAGED": "1", "SNOOPY_OUT": "/srv"})
	for name, tt := range map[string]struct {
		mf      managedFile
		env     map[string]string
		args    []string
		out     string
		names   []string // other than the variables
		ignored []string
	}{
		"environment":              {env: with(map[string]string{"SNOOPY_OUT": "/env"}), out: "/env"},
		"managed, as from systemd": {mf: rootFile(managed), env: managed, out: "/srv"},
		"managed, file alone":      {mf: rootFile(managed), out: "/srv"},
		"managed, user's own":      {mf: rootFile(map[string]string{"SNOOPY_MANAGED": "1"}), env: before070},
		"flags too":                {env: before070, args: flags, out: "/flag", names: removedFlags},
		"managed, flags too":       {mf: rootFile(managed), args: flags, out: "/srv", names: removedFlags, ignored: []string{"-out"}},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			res, err := resolveConfig(tt.mf, lookupMap(tt.env), tt.args, &out)
			if err != nil {
				t.Fatal(err)
			}
			if res.opts.outDir != tt.out || res.managed != (tt.mf.values != nil) {
				t.Errorf("outDir = %q, managed = %v", res.opts.outDir, res.managed)
			}
			if !slices.Equal(res.ignored, tt.ignored) {
				t.Errorf("ignored = %v, want %v", res.ignored, tt.ignored)
			}
			if len(res.warnings) != 1 || !strings.Contains(res.warnings[0], "snoopy-camera") {
				t.Fatalf("warnings = %q, want one that names snoopy-camera", res.warnings)
			}
			list := strings.Split(strings.TrimPrefix(strings.SplitN(res.warnings[0], ". ", 2)[0], "ignored settings that snoopy no longer has: "), ", ")
			var want []string
			for k := range before070 {
				want = append(want, k)
			}
			for _, f := range tt.names {
				want = append(want, "-"+f)
			}
			slices.Sort(list)
			slices.Sort(want)
			if !slices.Equal(list, want) {
				t.Errorf("warning names %v, want %v", list, want)
			}
			for _, secret := range []string{"s3cret", "viewer-name"} {
				if strings.Contains(res.warnings[0]+out.String(), secret) {
					t.Errorf("%q is shown", secret)
				}
			}
		})
	}
	t.Run("help", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := resolveConfig(managedFile{}, lookupMap(before070), []string{"-help"}, &out); !errors.Is(err, flag.ErrHelp) {
			t.Fatal(err)
		}
		for _, not := range []string{"rtsp", "-addr", "-port", "-image", "s3cret"} {
			if strings.Contains(out.String(), not) {
				t.Errorf("help shows %q:\n%s", not, out.String())
			}
		}
		if !strings.Contains(out.String(), "-segment") || !strings.Contains(out.String(), "(default 30m0s)") {
			t.Errorf("help lacks what is left:\n%s", out.String())
		}
	})
	t.Run("empty", func(t *testing.T) {
		res, err := resolveConfig(managedFile{}, lookupMap(map[string]string{"SNOOPY_ADDR": "", "SNOOPY_RTSP_PASSWORD": " "}), nil, io.Discard)
		if err != nil || len(res.warnings) != 0 {
			t.Errorf("warnings = %v, %v", res.warnings, err)
		}
	})
}
