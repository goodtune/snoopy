// Package onvif answers the parts of ONVIF (Profile S, plus motion events
// by PullPoint) that a video recorder needs to adopt and record one fixed
// H.264 camera. The camera cannot be reconfigured over the network: requests
// to change it are refused unless they ask for what is already so.
package onvif

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Paths the device answers on. SOAP requests are told apart by their
// namespace, so the exact path matters only for subscriptions.
const (
	devicePath   = "/onvif/device_service"
	mediaPath    = "/onvif/media_service"
	eventsPath   = "/onvif/event_service"
	subPath      = "/onvif/subscription/"
	snapshotPath = "/onvif/snapshot.jpg"
)

// model is the same on every computer: the camera's name is in its scopes and
// host name instead. Video recorders show it after the manufacturer: "Snoopy
// Camera".
const model = "Camera"

// Device is the camera. Set the exported fields, then call Init.
type Device struct {
	Name, Version  string
	UUID           string
	MAC            string // reported MAC address; empty: the interface's own
	User, Password string

	HTTPPort, RTSPPort int

	Width, Height, FPS, GOP, BitrateKbps int
	H264Profile                          func() string // Baseline, Main or High
	Snapshot                             func() ([]byte, error)
	Web                                  http.Handler // everything outside /onvif/, after signing in; may be nil
	Log                                  *slog.Logger

	// The rest may be nil.
	//
	// OnRequest is told about each SOAP request that was answered: the
	// service (device, media, events or other), the operation if it is one
	// that was carried out, else "other", and the result (ok, fault or
	// unauthorized).
	OnRequest func(ctx context.Context, service, action, result string)
	// OnAuthFailed is told about each sign-in that was wrong, by service
	// (onvif, http or that of a Token), not about requests without one.
	OnAuthFailed func(service string)
	// Wrap wraps the HTTP handler that Serve uses.
	Wrap func(http.Handler) http.Handler

	now      func() time.Time
	nonceKey [32]byte
	events   eventHub

	logMu  sync.Mutex
	logged map[string]string
}

// Init prepares the device for use.
func (d *Device) Init() {
	if d.now == nil {
		d.now = time.Now
	}
	_, _ = rand.Read(d.nonceKey[:])
	d.logged = map[string]string{}
	d.events.init(d.now)
}

// SetMotion tells subscribers whether something is happening on the screen.
func (d *Device) SetMotion(active bool) { d.events.set(active) }

// logOnce logs a message unless it was the last one of its kind, so that a
// client that keeps trying does not fill the log.
func (d *Device) logOnce(kind, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	d.logMu.Lock()
	seen := d.logged[kind] == msg
	d.logged[kind] = msg
	d.logMu.Unlock()
	if !seen {
		d.Log.Warn(msg)
	}
}

// Listen opens the ONVIF port.
func (d *Device) Listen(addr string) (net.Listener, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(addr, strconv.Itoa(d.HTTPPort)))
	if err != nil {
		return nil, fmt.Errorf("ONVIF server: %w", err)
	}
	return l, nil
}

// Serve answers requests on l until ctx is done.
func (d *Device) Serve(ctx context.Context, l net.Listener) error {
	h := http.Handler(d)
	if d.Wrap != nil {
		h = d.Wrap(d)
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      maxPull + 20*time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("ONVIF server: %w", err)
	}
	return nil
}

func (d *Device) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == snapshotPath && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		d.serveSnapshot(w, r)
	case strings.HasPrefix(r.URL.Path, "/onvif/") && r.Method == http.MethodPost:
		d.serveSOAP(w, r)
	case strings.HasPrefix(r.URL.Path, "/onvif/"):
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	case d.Web != nil:
		if d.signedIn(w, r) {
			d.Web.ServeHTTP(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

// signedIn checks HTTP Digest and otherwise asks for it.
func (d *Device) signedIn(w http.ResponseWriter, r *http.Request) bool {
	ok, present := d.digestOK(r)
	if !ok {
		if present && !d.staleNonce(r) {
			d.authFailed("http")
			d.logOnce("auth", "refused a sign-in from %s", remoteIP(r))
		}
		d.challenge(w)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
	return ok
}

func (d *Device) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	if !d.signedIn(w, r) {
		return
	}
	b, err := d.Snapshot()
	if err != nil {
		http.Error(w, "no picture", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// open are the operations ONVIF lets anyone call before signing in (core
// specification, access class PRE_AUTH). A client needs the clock to sign in.
var open = map[string]bool{
	nsDevice + " GetSystemDateAndTime":   true,
	nsDevice + " GetServices":            true,
	nsDevice + " GetServiceCapabilities": true,
	nsDevice + " GetCapabilities":        true,
	nsDevice + " GetHostname":            true,
	nsDevice + " GetWsdlUrl":             true,
	nsMedia + " GetServiceCapabilities":  true,
	nsEvents + " GetServiceCapabilities": true,
}

// call is one SOAP request.
type call struct {
	req  *http.Request
	op   *node
	host string // address the client reached us at
}

func (d *Device) serveSOAP(w http.ResponseWriter, r *http.Request) {
	header, op, err := readEnvelope(r.Body)
	action, body := "", ""
	if err == nil {
		c := &call{req: r, op: op, host: localIP(r)}
		if err = d.authorize(header, c); err == nil {
			action, body, err = d.dispatch(c)
		}
	}
	if r.Context().Err() != nil {
		return // the client went away
	}
	if op != nil {
		d.answered(r.Context(), op, err)
	}
	relatesTo := header.text("MessageID")
	if err != nil {
		var f *fault
		if !errors.As(err, &f) {
			f = &fault{status: http.StatusInternalServerError, code: "env:Receiver", subcodes: []string{"ter:Action"}, reason: err.Error()}
		}
		if f.challenge {
			d.challenge(w)
		}
		if action != "" || strings.HasPrefix(r.URL.Path, subPath) {
			action = "http://www.w3.org/2005/08/addressing/soap/fault"
		}
		writeEnvelope(w, f.status, action, relatesTo, f.body())
		return
	}
	writeEnvelope(w, http.StatusOK, action, relatesTo, body)
}

// answered tells OnRequest. The operation's name comes from the client, so it
// is passed on only if it is one that was carried out.
func (d *Device) answered(ctx context.Context, op *node, err error) {
	if d.OnRequest == nil {
		return
	}
	service, known := map[string]string{nsDevice: "device", nsMedia: "media", nsEvents: "events", nsWSNT: "events"}[op.XMLName.Space]
	action, result := op.XMLName.Local, "ok"
	if !known {
		service, action = "other", "other"
	}
	if err != nil {
		result = "fault"
		var f *fault
		if errors.As(err, &f) {
			if f.challenge {
				action, result = "other", "unauthorized"
			} else if len(f.subcodes) > 0 && f.subcodes[0] == "ter:ActionNotSupported" {
				action = "other"
			}
		}
	}
	d.OnRequest(ctx, service, action, result)
}

func (d *Device) authFailed(service string) {
	if d.OnAuthFailed != nil {
		d.OnAuthFailed(service)
	}
}

func (d *Device) authorize(header *node, c *call) error {
	if open[c.op.XMLName.Space+" "+c.op.XMLName.Local] {
		return nil
	}
	tok, hasTok := d.tokenOK(header)
	dig, hasDig := d.digestOK(c.req)
	if tok || dig {
		return nil
	}
	if hasTok || hasDig && !d.staleNonce(c.req) {
		d.authFailed("onvif")
	}
	if hasTok || hasDig {
		d.logOnce("auth", "ONVIF: refused a sign-in from %s", remoteIP(c.req))
	}
	return &fault{
		status: http.StatusUnauthorized, code: "env:Sender", subcodes: []string{"ter:NotAuthorized"},
		reason: "sender not authorized", challenge: true,
	}
}

// dispatch answers one operation: the WS-Addressing action (for events
// only), the body, or a fault.
func (d *Device) dispatch(c *call) (action, body string, err error) {
	op := c.op.XMLName.Local
	switch c.op.XMLName.Space {
	case nsDevice:
		body, err = d.device(c, op)
	case nsMedia:
		body, err = d.media(c, op)
	case nsEvents, nsWSNT:
		return d.eventCall(c, op)
	default:
		err = unsupported(op)
	}
	var f *fault
	if errors.As(err, &f) && len(f.subcodes) > 0 && f.subcodes[0] == "ter:ActionNotSupported" {
		d.logOnce("op "+op, "ONVIF: %s asked for %s, which is not supported", remoteIP(c.req), op)
	}
	return "", body, err
}

func localIP(r *http.Request) string {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		return a.IP.String()
	}
	h, _, _ := net.SplitHostPort(r.Host)
	return h
}

func remoteIP(r *http.Request) string {
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	return h
}

func (d *Device) url(c *call, path string) string {
	return "http://" + net.JoinHostPort(c.host, strconv.Itoa(d.HTTPPort)) + path
}

func (d *Device) device(c *call, op string) (string, error) {
	switch op {
	case "GetSystemDateAndTime":
		return "<tds:GetSystemDateAndTimeResponse><tds:SystemDateAndTime>" + dateTime(d.now()) + "</tds:SystemDateAndTime></tds:GetSystemDateAndTimeResponse>", nil
	case "SetSystemDateAndTime":
		return d.setTime(c.op)
	case "GetNTP":
		return "<tds:GetNTPResponse><tds:NTPInformation><tt:FromDHCP>false</tt:FromDHCP></tds:NTPInformation></tds:GetNTPResponse>", nil
	case "SetNTP":
		// Accepted and ignored: this computer keeps its own time.
		return "<tds:SetNTPResponse/>", nil
	case "GetServices":
		return d.services(c), nil
	case "GetServiceCapabilities":
		return `<tds:GetServiceCapabilitiesResponse><tds:Capabilities>` +
			`<tds:Network IPFilter="false" ZeroConfiguration="false" IPVersion6="false" DynDNS="false" NTP="0"/>` +
			`<tds:Security UsernameToken="true" HttpDigest="true" TLS1.2="false"/>` +
			`<tds:System DiscoveryResolve="false" DiscoveryBye="false" RemoteDiscovery="false" SystemBackup="false" SystemLogging="false" FirmwareUpgrade="false"/>` +
			`</tds:Capabilities></tds:GetServiceCapabilitiesResponse>`, nil
	case "GetCapabilities":
		return d.capabilities(c), nil
	case "GetDeviceInformation":
		return "<tds:GetDeviceInformationResponse>" + elem("tds:Manufacturer", "Snoopy") + elem("tds:Model", model) +
			elem("tds:FirmwareVersion", d.Version) + elem("tds:SerialNumber", d.serial()) + elem("tds:HardwareId", "snoopy-camera") +
			"</tds:GetDeviceInformationResponse>", nil
	case "GetHostname":
		return "<tds:GetHostnameResponse><tds:HostnameInformation><tt:FromDHCP>false</tt:FromDHCP>" + elem("tt:Name", hostLabel(d.Name)) +
			"</tds:HostnameInformation></tds:GetHostnameResponse>", nil
	case "GetNetworkInterfaces":
		return d.interfaces(c)
	case "GetNetworkProtocols":
		p := func(name string, port int) string {
			return "<tds:NetworkProtocols>" + elem("tt:Name", name) + "<tt:Enabled>true</tt:Enabled>" + elem("tt:Port", port) + "</tds:NetworkProtocols>"
		}
		return "<tds:GetNetworkProtocolsResponse>" + p("HTTP", d.HTTPPort) + p("RTSP", d.RTSPPort) + "</tds:GetNetworkProtocolsResponse>", nil
	case "GetScopes":
		var b strings.Builder
		for _, s := range d.scopes() {
			b.WriteString("<tds:Scopes><tt:ScopeDef>Fixed</tt:ScopeDef>" + elem("tt:ScopeItem", s) + "</tds:Scopes>")
		}
		return "<tds:GetScopesResponse>" + b.String() + "</tds:GetScopesResponse>", nil
	case "GetDiscoveryMode":
		return "<tds:GetDiscoveryModeResponse><tds:DiscoveryMode>Discoverable</tds:DiscoveryMode></tds:GetDiscoveryModeResponse>", nil
	case "GetWsdlUrl":
		return "<tds:GetWsdlUrlResponse>" + elem("tds:WsdlUrl", "http://www.onvif.org/") + "</tds:GetWsdlUrlResponse>", nil
	case "GetUsers":
		return "<tds:GetUsersResponse><tds:User>" + elem("tt:Username", d.User) + "<tt:UserLevel>User</tt:UserLevel></tds:User></tds:GetUsersResponse>", nil
	}
	return "", unsupported(op)
}

func (d *Device) serial() string { return strings.ReplaceAll(d.UUID, "-", "")[:12] }

func (d *Device) scopes() []string {
	const p = "onvif://www.onvif.org/"
	return []string{
		p + "type/video_encoder", p + "type/Network_Video_Transmitter", p + "Profile/Streaming",
		p + "name/" + url.PathEscape(d.Name), p + "hardware/snoopy-camera",
	}
}

// hostLabel keeps what may be in a host name.
func hostLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, s)
	return strings.Trim(s, "-")
}

func dateTime(now time.Time) string {
	part := func(name string, t time.Time) string {
		return fmt.Sprintf("<tt:%s><tt:Time><tt:Hour>%d</tt:Hour><tt:Minute>%d</tt:Minute><tt:Second>%d</tt:Second></tt:Time>"+
			"<tt:Date><tt:Year>%d</tt:Year><tt:Month>%d</tt:Month><tt:Day>%d</tt:Day></tt:Date></tt:%s>",
			name, t.Hour(), t.Minute(), t.Second(), t.Year(), t.Month(), t.Day(), name)
	}
	// The offset already includes daylight saving, so the zone is given as
	// one without. POSIX counts it westwards: UTC+10 is "UTC-10".
	_, off := now.Zone()
	sign := "-"
	if off < 0 {
		sign, off = "+", -off
	}
	tz := fmt.Sprintf("UTC%s%d", sign, off/3600)
	if m := off / 60 % 60; m != 0 {
		tz += fmt.Sprintf(":%02d", m)
	}
	return "<tt:DateTimeType>NTP</tt:DateTimeType><tt:DaylightSavings>false</tt:DaylightSavings>" +
		"<tt:TimeZone>" + elem("tt:TZ", tz) + "</tt:TimeZone>" + part("UTCDateTime", now.UTC()) + part("LocalDateTime", now)
}

// setTime accepts NTP, and a manual time that agrees with the clock.
func (d *Device) setTime(op *node) (string, error) {
	const done = "<tds:SetSystemDateAndTimeResponse/>"
	if op.text("DateTimeType") != "Manual" {
		return done, nil
	}
	var v [6]int
	for i, p := range [][]string{{"Date", "Year"}, {"Date", "Month"}, {"Date", "Day"}, {"Time", "Hour"}, {"Time", "Minute"}, {"Time", "Second"}} {
		n, err := strconv.Atoi(op.text("UTCDateTime", p[0], p[1]))
		if err != nil {
			return "", badRequest("invalid UTCDateTime", "ter:InvalidArgVal", "ter:InvalidDateTime")
		}
		v[i] = n
	}
	want := time.Date(v[0], time.Month(v[1]), v[2], v[3], v[4], v[5], 0, time.UTC)
	if off := want.Sub(d.now()); off > 5*time.Second || off < -5*time.Second {
		d.logOnce("clock", "ONVIF: refused to set the clock, which is %s away from the video recorder's", off.Round(time.Second))
		return "", badRequest("the clock of this computer cannot be set over ONVIF", "ter:InvalidArgVal", "ter:InvalidDateTime")
	}
	return done, nil
}

func (d *Device) services(c *call) string {
	var b strings.Builder
	for _, s := range [][2]string{{nsDevice, devicePath}, {nsMedia, mediaPath}, {nsEvents, eventsPath}} {
		b.WriteString("<tds:Service>" + elem("tds:Namespace", s[0]) + elem("tds:XAddr", d.url(c, s[1])) +
			"<tds:Version><tt:Major>2</tt:Major><tt:Minor>5</tt:Minor></tds:Version></tds:Service>")
	}
	return "<tds:GetServicesResponse>" + b.String() + "</tds:GetServicesResponse>"
}

func (d *Device) capabilities(c *call) string {
	cat := c.op.text("Category")
	want := func(s string) bool { return cat == "" || cat == "All" || cat == s }
	b := "<tds:GetCapabilitiesResponse><tds:Capabilities>"
	if want("Device") {
		b += "<tt:Device>" + elem("tt:XAddr", d.url(c, devicePath)) +
			"<tt:Network><tt:IPFilter>false</tt:IPFilter><tt:ZeroConfiguration>false</tt:ZeroConfiguration><tt:IPVersion6>false</tt:IPVersion6><tt:DynDNS>false</tt:DynDNS></tt:Network>" +
			"<tt:System><tt:DiscoveryResolve>false</tt:DiscoveryResolve><tt:DiscoveryBye>false</tt:DiscoveryBye><tt:RemoteDiscovery>false</tt:RemoteDiscovery>" +
			"<tt:SystemBackup>false</tt:SystemBackup><tt:SystemLogging>false</tt:SystemLogging><tt:FirmwareUpgrade>false</tt:FirmwareUpgrade>" +
			"<tt:SupportedVersions><tt:Major>2</tt:Major><tt:Minor>5</tt:Minor></tt:SupportedVersions></tt:System>" +
			"<tt:IO><tt:InputConnectors>0</tt:InputConnectors><tt:RelayOutputs>0</tt:RelayOutputs></tt:IO></tt:Device>"
	}
	if want("Events") {
		b += "<tt:Events>" + elem("tt:XAddr", d.url(c, eventsPath)) +
			"<tt:WSSubscriptionPolicySupport>false</tt:WSSubscriptionPolicySupport><tt:WSPullPointSupport>true</tt:WSPullPointSupport>" +
			"<tt:WSPausableSubscriptionManagerInterfaceSupport>false</tt:WSPausableSubscriptionManagerInterfaceSupport></tt:Events>"
	}
	if want("Media") {
		b += "<tt:Media>" + elem("tt:XAddr", d.url(c, mediaPath)) +
			"<tt:StreamingCapabilities><tt:RTPMulticast>false</tt:RTPMulticast><tt:RTP_TCP>true</tt:RTP_TCP><tt:RTP_RTSP_TCP>true</tt:RTP_RTSP_TCP></tt:StreamingCapabilities></tt:Media>"
	}
	return b + "</tds:Capabilities></tds:GetCapabilitiesResponse>"
}

func (d *Device) interfaces(c *call) (string, error) {
	name, mac, bits := "eth0", d.MAC, 24
	ifs, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, i := range ifs {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.String() == c.host {
				name = i.Name
				bits, _ = n.Mask.Size()
				if mac == "" {
					mac = i.HardwareAddr.String()
				}
			}
		}
	}
	if mac == "" {
		mac = "00:00:00:00:00:00"
	}
	return `<tds:GetNetworkInterfacesResponse><tds:NetworkInterfaces token="` + esc(name) + `"><tt:Enabled>true</tt:Enabled>` +
		"<tt:Info>" + elem("tt:Name", name) + elem("tt:HwAddress", mac) + "<tt:MTU>1500</tt:MTU></tt:Info>" +
		"<tt:IPv4><tt:Enabled>true</tt:Enabled><tt:Config><tt:Manual>" + elem("tt:Address", c.host) + elem("tt:PrefixLength", bits) +
		"</tt:Manual><tt:DHCP>false</tt:DHCP></tt:Config></tt:IPv4></tds:NetworkInterfaces></tds:GetNetworkInterfacesResponse>", nil
}
