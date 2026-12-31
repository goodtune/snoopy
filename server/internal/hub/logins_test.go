package hub

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"snoopy/internal/camera/onvif"
	"snoopy/internal/hub/hubtest"
	"snoopy/internal/hub/registry"
)

func TestParseCameraLogins(t *testing.T) {
	got, err := parseCameraLogins(" desk=viewer:a:b=c , *=other:pw,")
	if err != nil || len(got) != 2 || got[0] != (CameraLogin{"desk", "viewer", "a:b=c"}) || got[1] != (CameraLogin{"*", "other", "pw"}) {
		t.Errorf("%+v, %v", got, err)
	}
	for _, s := range []string{"hunter2", "desk=hunter2", "desk=:hunter2", "=viewer:hunter2", "desk=viewer:"} {
		if _, err := parseCameraLogins(s); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v", s, err)
		}
	}
	var help bytes.Buffer
	_, _ = ParseConfig(lookup(map[string]string{"SNOOPY_HUB_CAMERA_LOGINS": "desk=viewer:hunter2"}), []string{"-help"}, &help)
	if strings.Contains(help.String(), "hunter2") {
		t.Error("a camera's password is shown in -help")
	}
}

// The hub shows the cameras' pictures only behind a sign-in.
func TestCameraLoginsNeedASignIn(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{nil, false},
		{[]string{"-addr", "192.0.2.1"}, false},
		{[]string{"-user", "u", "-password", "p"}, true},
		{[]string{"-addr", "127.0.0.1"}, true},
		{[]string{"-addr", "::1"}, true},
	} {
		_, err := ParseConfig(lookup(map[string]string{"SNOOPY_HUB_CAMERA_LOGINS": "desk=viewer:hunter2"}), tc.args, io.Discard)
		if (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%v: %v", tc.args, err)
		}
	}
}

func TestFindLogin(t *testing.T) {
	known := []registry.Service{
		{Name: "Desk", Host: "pc-1.local.", Addresses: []string{"192.0.2.1"}, Port: 8000},
		{Name: "Laptop", Host: "pc-2.local", Addresses: []string{"192.0.2.2"}, Port: 8000},
		{Name: "Other", Host: "pc-3.local", Addresses: []string{"192.0.2.3"}, Port: 8000},
	}
	logins := []CameraLogin{{"*", "any", "1"}, {"desk", "a", "2"}, {"pc-2", "b", "3"}}
	for server, want := range map[string]string{"192.0.2.1:8000": "2", "192.0.2.2:8000": "3", "192.0.2.3:8000": "1", "192.0.2.4:8000": "", "192.0.2.1:80": ""} {
		if _, pw, ok := findLogin(logins, known, server); pw != want || ok != (want != "") {
			t.Errorf("%s: %q, %v", server, pw, ok)
		}
	}
}

// The hub shows the picture of a desktop that asks for a sign-in the way
// snoopy-camera does, and none without the right one.
func TestRunWithCamera(t *testing.T) {
	desktop := hubtest.NewFake()
	defer desktop.Close()
	desktop.Publish("1.jpg", []byte("\xff\xd8one\xff\xd9"))
	camera := &onvif.Device{User: "viewer", Password: "hunter2", Web: desktop.Server.Config.Handler, Logf: t.Logf}
	camera.Init()
	srv := httptest.NewServer(camera)
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	for password, want := range map[string]int{"hunter2": 1, "wrong": 0} {
		run := startRun(t, Config{
			Addr: "127.0.0.1", PlainHTTP: true, ProbeInterval: time.Second,
			Static:       mustStatic(t, "desk="+addr),
			CameraLogins: []CameraLogin{{"desk", "viewer", password}},
		})
		get := func(path string) string {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+run.app.String()+path, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return ""
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return string(b)
		}
		if want == 1 {
			waitFor(t, func() bool { return strings.Contains(get("/api/services"), "/images/1.jpg") })
		} else {
			time.Sleep(1500 * time.Millisecond) // two health checks
			if s := get("/api/services"); !strings.Contains(s, `"online":false`) || strings.Contains(s, "/images/1.jpg") {
				t.Errorf("without the right password: %s", s)
			}
		}
		if err := run.stop(); err != nil {
			t.Error(err)
		}
		if strings.Contains(run.logs.String(), password) {
			t.Error("the password is logged")
		}
	}
}
