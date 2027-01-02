package hub

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"snoopy/internal/archive"
)

const (
	hubToken    = "hub-token-hub-token-hub-token"
	cameraToken = "camera-token-camera-token-1"
)

func TestArchiveSettings(t *testing.T) {
	good := map[string]string{"SNOOPY_HUB_MCP_TOKEN": hubToken, "SNOOPY_HUB_CAMERA_ARCHIVE_TOKENS": "desk=" + cameraToken + ", *=" + cameraToken + "=="}
	c, err := ParseConfig(lookup(good), nil, io.Discard)
	if err != nil || c.MCPToken != hubToken || len(c.ArchiveTokens) != 2 || c.ArchiveTokens[1] != (ArchiveToken{"*", cameraToken + "=="}) {
		t.Fatalf("%+v, %v", c, err)
	}
	for _, bad := range []map[string]string{
		{"SNOOPY_HUB_MCP_TOKEN": "hunter2"},
		{"SNOOPY_HUB_MCP_TOKEN": ""},
		{"SNOOPY_HUB_MCP_TOKEN": cameraToken},
		{"SNOOPY_HUB_USER": "viewer", "SNOOPY_HUB_PASSWORD": hubToken},
		{"SNOOPY_HUB_CAMERA_ARCHIVE_TOKENS": ""},
		{"SNOOPY_HUB_CAMERA_ARCHIVE_TOKENS": "desk=hunter2"},
		{"SNOOPY_HUB_CAMERA_ARCHIVE_TOKENS": cameraToken},
	} {
		env := maps.Clone(good)
		maps.Copy(env, bad)
		_, err := ParseConfig(lookup(env), nil, io.Discard)
		if err == nil || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), hubToken) || strings.Contains(err.Error(), cameraToken) {
			t.Errorf("%v: %v", bad, err)
		}
	}
	var help bytes.Buffer
	_, _ = ParseConfig(lookup(good), []string{"-help"}, &help)
	if strings.Contains(help.String(), hubToken) || strings.Contains(help.String(), cameraToken) {
		t.Error("a token is in the help")
	}
}

func TestMCPNeedsItsToken(t *testing.T) {
	c := Config{Addr: "127.0.0.1", PlainHTTP: true, ProbeInterval: time.Second, User: "viewer", Password: "pw"}
	status := func(base, path, user, password, bearer string) (int, http.Header) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if user != "" {
			req.SetBasicAuth(user, password)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header
	}

	r := startRun(t, c) // no token: there is no such page
	if s, _ := status("http://"+r.app.String(), "/mcp", "viewer", "pw", ""); s != http.StatusNotFound && s != http.StatusMethodNotAllowed {
		t.Errorf("without a token set: %d", s)
	}
	if s, _ := status("http://"+r.app.String(), "/mcp", "", "", hubToken); s != http.StatusUnauthorized {
		t.Errorf("without a token set, nobody signed in: %d", s)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}

	c.MCPToken, c.ArchiveTokens = hubToken, []ArchiveToken{{"*", cameraToken}}
	r = startRun(t, c)
	base := "http://" + r.app.String()
	for _, x := range []struct {
		path, user, password, bearer string
		want                         int
	}{
		{archive.MCPPath, "", "", "", 401},
		{archive.MCPPath, "viewer", "pw", "", 401}, // may watch, but not look back
		{archive.MCPPath, "", "", "pw", 401},
		{archive.MCPPath, "", "", cameraToken, 401},
		{archive.MCPPath, "", "", hubToken + "x", 401},
		{archive.MCPPath, "", "", hubToken, 200},
		{archive.DownloadPath, "", "", "", 403},
		{archive.DownloadPath, "", "", hubToken, 403}, // needs a signature
		{"/api/services", "", "", hubToken, 401},
	} {
		got, h := status(base, x.path, x.user, x.password, x.bearer)
		if got != x.want || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%+v: %d %v", x, got, h)
		}
		if got == 401 && x.path == archive.MCPPath && !strings.HasPrefix(h.Get("WWW-Authenticate"), "Bearer ") {
			t.Errorf("challenge: %q", h.Get("WWW-Authenticate"))
		}
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	logs := r.logs.String()
	if strings.Count(logs, "refused a sign-in to the MCP server") != 1 || strings.Contains(logs, hubToken) || strings.Contains(logs, cameraToken) {
		t.Errorf("logs: %s", logs)
	}
}
