//go:build system

// System tests of a running snoopy-camera, with an independent ONVIF client.
//
//	cd systemtest
//	SNOOPY_TEST_CAMERA=http://HOST:8000 SNOOPY_CAMERA_USER=... SNOOPY_CAMERA_PASSWORD=... \
//	  go test -tags system -count=1 -v ./...
//
// SNOOPY_TEST_MOTION=1 also needs something moving on the desktop's screen.
package systemtest

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0x524a/onvif-go"
)

func env(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s is not set", name)
	}
	return v
}

func client(t *testing.T, user, password string) *onvif.Client {
	t.Helper()
	c, err := onvif.NewClient(strings.TrimRight(env(t, "SNOOPY_TEST_CAMERA"), "/")+"/onvif/device_service",
		onvif.WithCredentials(user, password), onvif.WithTimeout(40*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func signedIn(t *testing.T) (*onvif.Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	c := client(t, env(t, "SNOOPY_CAMERA_USER"), env(t, "SNOOPY_CAMERA_PASSWORD"))
	if err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	return c, ctx
}

func TestCameraDescribesItself(t *testing.T) {
	c, ctx := signedIn(t)
	info, err := c.GetDeviceInformation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Manufacturer != "Snoopy" {
		t.Errorf("manufacturer %q", info.Manufacturer)
	}
	if info.Model != "Camera" {
		t.Errorf("model %q", info.Model)
	}
	profiles, err := c.GetProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) == 0 {
		t.Fatal("no profiles")
	}
	uri, err := c.GetStreamURI(ctx, profiles[0].Token)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uri.URI, "rtsp://") {
		t.Errorf("stream address %q", uri.URI)
	}
	still, err := c.GetSnapshotURI(ctx, profiles[0].Token)
	if err != nil {
		t.Fatal(err)
	}
	jpeg, err := c.DownloadFile(ctx, still.URI)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(jpeg), "\xff\xd8") {
		t.Errorf("the still is not a JPEG (%d bytes)", len(jpeg))
	}
}

func TestCameraRefusesWrongSignIn(t *testing.T) {
	user, password := env(t, "SNOOPY_CAMERA_USER"), env(t, "SNOOPY_CAMERA_PASSWORD")
	for name, who := range map[string][2]string{
		"wrong password": {user, password + "x"},
		"wrong user":     {user + "x", password},
		"no sign-in":     {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			c := client(t, who[0], who[1])
			if _, err := c.GetDeviceInformation(ctx); err == nil || !strings.Contains(err.Error(), "NotAuthorized") && !strings.Contains(err.Error(), "401") {
				t.Errorf("GetDeviceInformation: want a refused sign-in, got %v", err)
			}
			if _, err := c.GetProfiles(ctx); err == nil {
				t.Error("GetProfiles was answered")
			}
		})
	}
}

func TestCameraReportsMotion(t *testing.T) {
	env(t, "SNOOPY_TEST_MOTION")
	c, ctx := signedIn(t)
	life := time.Minute
	sub, err := c.CreatePullPointSubscription(ctx, "", &life, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Unsubscribe(context.WithoutCancel(ctx), sub.SubscriptionReference)
	for end := time.Now().Add(time.Minute); time.Now().Before(end); {
		msgs, err := c.PullMessages(ctx, sub.SubscriptionReference, 10*time.Second, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			for _, d := range m.Message.Data {
				t.Logf("%s %s %s=%s", m.Topic, m.Message.PropertyOperation, d.Name, d.Value)
				if d.Name == "IsMotion" && d.Value == "true" {
					return
				}
			}
		}
	}
	t.Error("no motion within a minute")
}
