package onvif

import (
	"crypto/sha1" //nolint:gosec // as in the profile under test
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"snoopy/internal/digest"
	"snoopy/internal/telemetry"
)

const user, password = "viewer", "s3cret & <odd>"

func testDevice(t *testing.T) (*Device, *httptest.Server) {
	t.Helper()
	d := &Device{
		Name: "Desk & 1", Version: "1.2.3", UUID: "8a7b6c5d-0000-8000-8000-000000000001", MAC: "02:00:00:00:00:01",
		User: user, Password: password, HTTPPort: 8000, RTSPPort: 8555,
		Width: 1920, Height: 1080, FPS: 5, GOP: 10, BitrateKbps: 4000,
		H264Profile: func() string { return "High" },
		Snapshot:    func() ([]byte, error) { return []byte("jpeg"), nil },
		Log:         telemetry.Logf(t.Logf),
	}
	d.Init()
	s := httptest.NewServer(d)
	t.Cleanup(s.Close)
	return d, s
}

// token is a WS-UsernameToken header.
func token(user, pw string, at time.Time) string {
	nonce := []byte("0123456789abcdef")
	created := at.UTC().Format("2006-01-02T15:04:05.000Z")
	h := sha1.Sum([]byte(string(nonce) + created + pw)) //nolint:gosec // as in the profile
	b := base64.StdEncoding
	return `<Security xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"><UsernameToken><Username>` + user +
		`</Username><Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">` + b.EncodeToString(h[:]) +
		`</Password><Nonce>` + b.EncodeToString(nonce) + `</Nonce><Created xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">` + created +
		`</Created></UsernameToken></Security>`
}

func post(t *testing.T, url, header, op string) (int, *node, string) {
	t.Helper()
	resp, err := http.Post(url, "application/soap+xml", strings.NewReader(
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Header>`+header+`</s:Header><s:Body>`+op+`</s:Body></s:Envelope>`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var env node
	if err := xml.Unmarshal(b, &env); err != nil {
		t.Fatalf("response is not XML: %v\n%s", err, b)
	}
	return resp.StatusCode, env.at("Body"), string(b)
}

func op(ns, name, inner string) string {
	return "<" + name + ` xmlns="` + ns + `">` + inner + "</" + name + ">"
}

func signedIn() string { return token(user, password, time.Now()) }

func TestSignIn(t *testing.T) {
	_, s := testDevice(t)
	info := op(nsDevice, "GetDeviceInformation", "")
	plain := strings.Replace(signedIn(), "#PasswordDigest", "#PasswordText", 1)
	for _, tt := range []struct {
		name, header, op string
		want             int
	}{
		{"clock needs no sign-in", "", op(nsDevice, "GetSystemDateAndTime", ""), 200},
		{"capabilities need no sign-in", "", op(nsDevice, "GetCapabilities", ""), 200},
		{"no credentials", "", info, 401},
		{"right", signedIn(), info, 200},
		{"wrong password", token(user, "nope", time.Now()), info, 401},
		{"wrong user", token("root", password, time.Now()), info, 401},
		{"old", token(user, password, time.Now().Add(-10*time.Minute)), info, 401},
		{"future", token(user, password, time.Now().Add(10*time.Minute)), info, 401},
		{"plain text", plain, info, 401},
		{"stream address", "", op(nsMedia, "GetStreamUri", "<ProfileToken>main</ProfileToken>"), 401},
		{"events", "", op(nsEvents, "CreatePullPointSubscription", ""), 401},
		{"same name in another namespace", "", op(nsMedia, "GetSystemDateAndTime", ""), 401},
	} {
		if got, _, body := post(t, s.URL+devicePath, tt.header, tt.op); got != tt.want {
			t.Errorf("%s: status %d, want %d\n%s", tt.name, got, tt.want, body)
		}
	}
}

func TestDigest(t *testing.T) {
	d, s := testDevice(t)
	get := func(authz string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, s.URL+snapshotPath, nil)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	answer := func(nonce, uri, pw string) string {
		r := digest.Response(user, realm, pw, "GET", uri, nonce, "00000001", "abc")
		return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", qop=auth, nc=00000001, cnonce="abc", response="%s"`, user, realm, nonce, uri, r)
	}
	resp := get("")
	p := digest.Params(strings.TrimPrefix(resp.Header.Get("WWW-Authenticate"), "Digest "))
	if resp.StatusCode != 401 || p["nonce"] == "" {
		t.Fatalf("no challenge: %d %v", resp.StatusCode, resp.Header)
	}
	if got := get(answer(p["nonce"], snapshotPath, password)).StatusCode; got != 200 {
		t.Errorf("right password: %d", got)
	}
	if got := get(answer(p["nonce"], snapshotPath, "nope")).StatusCode; got != 401 {
		t.Errorf("wrong password: %d", got)
	}
	if got := get(answer(p["nonce"], devicePath, password)).StatusCode; got != 401 {
		t.Errorf("answer for another address: %d", got)
	}
	if got := get(answer("5f000000-00", snapshotPath, password)).StatusCode; got != 401 {
		t.Errorf("made-up nonce: %d", got)
	}
	if got := get(answer(d.nonce(time.Now().Add(-clockSkew-time.Second)), snapshotPath, password)).StatusCode; got != 401 {
		t.Errorf("expired nonce: %d", got)
	}
	if got := get("Basic dmlld2VyOnMzY3JldA==").StatusCode; got != 401 {
		t.Errorf("basic: %d", got)
	}
}

func TestDescription(t *testing.T) {
	_, s := testDevice(t)
	call := func(ns, name, inner string) *node {
		t.Helper()
		st, body, raw := post(t, s.URL+mediaPath, signedIn(), op(ns, name, inner))
		if st != 200 {
			t.Fatalf("%s: %d %s", name, st, raw)
		}
		return body.at(name + "Response")
	}
	info := call(nsDevice, "GetDeviceInformation", "")
	for field, want := range map[string]string{
		"Manufacturer": "Snoopy", "Model": "Camera", "FirmwareVersion": "1.2.3",
		"SerialNumber": "8a7b6c5d0000", "HardwareId": "snoopy-camera",
	} {
		if got := info.text(field); got != want {
			t.Errorf("device information: %s is %q, want %q", field, got, want)
		}
	}
	if h := call(nsDevice, "GetHostname", "").text("HostnameInformation", "Name"); h != "Desk---1" {
		t.Errorf("host name %q", h)
	}
	if _, _, raw := post(t, s.URL+devicePath, signedIn(), op(nsDevice, "GetScopes", "")); !strings.Contains(raw, "onvif://www.onvif.org/name/Desk%20&amp;%201<") {
		t.Errorf("the name is not in the scopes: %s", raw)
	}
	if ps := call(nsMedia, "GetProfiles", "").Nodes; len(ps) != 2 ||
		ps[0].text("VideoEncoderConfiguration", "Resolution", "Width") != "1920" || ps[0].attr("token") != "main" {
		t.Errorf("profiles: %+v", ps)
	}
	if u := call(nsMedia, "GetStreamUri", "<ProfileToken>sub</ProfileToken>").text("MediaUri", "Uri"); u != "rtsp://127.0.0.1:8555/sub" {
		t.Errorf("stream address %q", u)
	}
	if m := call(nsDevice, "GetNetworkInterfaces", "").text("NetworkInterfaces", "Info", "HwAddress"); m != "02:00:00:00:00:01" {
		t.Errorf("MAC address %q", m)
	}
	if st, _, raw := post(t, s.URL+mediaPath, signedIn(), op(nsMedia, "GetStreamUri", "<ProfileToken>x</ProfileToken>")); st != 400 || !strings.Contains(raw, "ter:NoProfile") {
		t.Errorf("unknown profile: %d %s", st, raw)
	}
	if st, _, raw := post(t, s.URL+devicePath, signedIn(), op(nsDevice, "SystemReboot", "")); st != 500 || !strings.Contains(raw, "ter:ActionNotSupported") {
		t.Errorf("unsupported: %d %s", st, raw)
	}
}

func TestCannotBeReconfigured(t *testing.T) {
	_, s := testDevice(t)
	set := func(fps int) (int, string) {
		st, _, raw := post(t, s.URL+mediaPath, signedIn(), op(nsMedia, "SetVideoEncoderConfiguration", fmt.Sprintf(
			`<Configuration token="encoder_main"><Encoding>H264</Encoding><Resolution><Width>1920</Width><Height>1080</Height></Resolution><RateControl><FrameRateLimit>%d</FrameRateLimit></RateControl></Configuration>`, fps)))
		return st, raw
	}
	if st, raw := set(5); st != 200 {
		t.Errorf("same settings: %d %s", st, raw)
	}
	if st, raw := set(15); st != 400 || !strings.Contains(raw, "ter:ConfigModify") {
		t.Errorf("other settings: %d %s", st, raw)
	}
	at := func(tm time.Time) string {
		tm = tm.UTC()
		return op(nsDevice, "SetSystemDateAndTime", fmt.Sprintf(`<DateTimeType>Manual</DateTimeType><UTCDateTime><Time><Hour>%d</Hour><Minute>%d</Minute><Second>%d</Second></Time><Date><Year>%d</Year><Month>%d</Month><Day>%d</Day></Date></UTCDateTime>`,
			tm.Hour(), tm.Minute(), tm.Second(), tm.Year(), tm.Month(), tm.Day()))
	}
	if st, _, raw := post(t, s.URL+devicePath, signedIn(), at(time.Now())); st != 200 {
		t.Errorf("same time: %d %s", st, raw)
	}
	if st, _, _ := post(t, s.URL+devicePath, signedIn(), at(time.Now().Add(time.Hour))); st != 400 {
		t.Errorf("other time: %d", st)
	}
}

func TestMotionEvents(t *testing.T) {
	d, s := testDevice(t)
	subscribe := func(filter string) string {
		t.Helper()
		st, body, raw := post(t, s.URL+eventsPath, signedIn(), op(nsEvents, "CreatePullPointSubscription", filter+"<InitialTerminationTime>PT60S</InitialTerminationTime>"))
		if st != 200 {
			t.Fatalf("subscribe: %d %s", st, raw)
		}
		addr := body.text("CreatePullPointSubscriptionResponse", "SubscriptionReference", "Address")
		_, id, ok := strings.Cut(addr, subPath)
		if !ok {
			t.Fatalf("subscription address %q", addr)
		}
		return s.URL + subPath + id
	}
	pull := func(url, timeout string) string {
		t.Helper()
		st, _, raw := post(t, url, signedIn(), op(nsEvents, "PullMessages", "<Timeout>"+timeout+"</Timeout><MessageLimit>10</MessageLimit>"))
		if st != 200 {
			t.Fatalf("pull: %d %s", st, raw)
		}
		return raw
	}
	all := subscribe("")
	one := subscribe("<Filter><TopicExpression>tns1:VideoSource//.</TopicExpression></Filter>")

	first := pull(all, "PT0S")
	if strings.Count(first, `PropertyOperation="Initialized"`) != 2 || !strings.Contains(first, `Name="IsMotion" Value="false"`) {
		t.Errorf("first pull: %s", first)
	}
	if again := pull(all, "PT0S"); strings.Contains(again, "NotificationMessage") {
		t.Errorf("events delivered twice: %s", again)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		d.SetMotion(true)
		d.SetMotion(true)
	}()
	start := time.Now()
	got := pull(all, "PT20S")
	if strings.Count(got, `PropertyOperation="Changed"`) != 2 || !strings.Contains(got, `Name="IsMotion" Value="true"`) || !strings.Contains(got, `Name="State" Value="true"`) {
		t.Errorf("motion: %s", got)
	}
	if time.Since(start) > 10*time.Second {
		t.Error("the waiting pull was not answered when motion started")
	}
	if got := pull(one, "PT0S"); strings.Contains(got, "CellMotionDetector") || strings.Count(got, "MotionAlarm") != 2 {
		t.Errorf("filtered: %s", got)
	}
	if st, _, _ := post(t, all, signedIn(), op(nsWSNT, "Renew", "<TerminationTime>PT60S</TerminationTime>")); st != 200 {
		t.Errorf("renew: %d", st)
	}
	if st, _, _ := post(t, all, signedIn(), op(nsWSNT, "Unsubscribe", "")); st != 200 {
		t.Errorf("unsubscribe: %d", st)
	}
	if st, _, _ := post(t, all, signedIn(), op(nsEvents, "PullMessages", "<Timeout>PT0S</Timeout>")); st != 400 {
		t.Errorf("pull after unsubscribe: %d", st)
	}
	if st, _, raw := post(t, s.URL+eventsPath, signedIn(), op(nsEvents, "GetEventProperties", "")); st != 200 || !strings.Contains(raw, "<CellMotionDetector>") {
		t.Errorf("event properties: %d %s", st, raw)
	}
}

func TestSubscriptionsEnd(t *testing.T) {
	now := time.Now()
	var h eventHub
	h.init(func() time.Time { return now })
	for range maxSubscriptions + 5 {
		h.subscribe(time.Minute, []bool{true, true})
	}
	if len(h.subs) != maxSubscriptions {
		t.Errorf("%d subscriptions", len(h.subs))
	}
	for i := range 3 * maxQueued {
		h.set(i%2 == 0)
	}
	if n := len(h.subs[0].queue); n != maxQueued {
		t.Errorf("%d queued", n)
	}
	now = now.Add(2 * time.Minute)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sweep(); len(h.subs) != 0 {
		t.Errorf("%d subscriptions left", len(h.subs))
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"PT60S": time.Minute, "PT1M30.5S": 90500 * time.Millisecond, "P1DT1H": 25 * time.Hour} {
		if got, ok := parseDuration(in); !ok || got != want {
			t.Errorf("%s: %v %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "P", "PT", "P1Y", "60", "-PT1S"} {
		if got, ok := parseDuration(in); ok {
			t.Errorf("%q: accepted as %v", in, got)
		}
	}
}

func TestDiscovery(t *testing.T) {
	d, _ := testDevice(t)
	probe := func(types string) []byte {
		return d.probeMatch([]byte(`<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns:w="http://schemas.xmlsoap.org/ws/2004/08/addressing"><e:Header><w:MessageID>uuid:1&amp;2</w:MessageID></e:Header>`+
			`<e:Body><Probe xmlns="http://schemas.xmlsoap.org/ws/2005/04/discovery">`+types+`</Probe></e:Body></e:Envelope>`), "192.0.2.20")
	}
	for _, types := range []string{"", "<Types>dn:NetworkVideoTransmitter</Types>", "<Types>tds:Device</Types>"} {
		var env node
		if err := xml.Unmarshal(probe(types), &env); err != nil {
			t.Fatalf("%q: %v", types, err)
		}
		m := env.at("Body", "ProbeMatches", "ProbeMatch")
		if m.text("XAddrs") != "http://192.0.2.20:8000/onvif/device_service" || env.text("Header", "RelatesTo") != "uuid:1&2" || !strings.Contains(m.text("Scopes"), "name/Desk%20&%201") {
			t.Errorf("%q: %+v", types, m)
		}
	}
	if probe("<Types>printer</Types>") != nil || d.probeMatch([]byte("junk"), "192.0.2.20") != nil {
		t.Error("answered something that was not for cameras")
	}
}
