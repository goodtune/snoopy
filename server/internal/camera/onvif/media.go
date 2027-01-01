package onvif

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

const (
	sourceToken       = "video_source"
	sourceConfigToken = "video_source_config"
)

// The one stream is offered twice, as the high and the low quality profile
// that video recorders look for.
var profiles = []struct{ token, name, encoder, path string }{
	{"main", "High", "encoder_main", "/main"},
	{"sub", "Low", "encoder_sub", "/sub"},
}

func (d *Device) media(c *call, op string) (string, error) {
	resp := func(body string) string { return "<trt:" + op + "Response>" + body + "</trt:" + op + "Response>" }
	switch op {
	case "GetServiceCapabilities":
		return resp(`<trt:Capabilities SnapshotUri="true" Rotation="false" VideoSourceMode="false" OSD="false">` +
			`<trt:ProfileCapabilities MaximumNumberOfProfiles="2"/>` +
			`<trt:StreamingCapabilities RTPMulticast="false" RTP_TCP="true" RTP_RTSP_TCP="true" NonAggregateControl="false" NoRTSPStreaming="false"/></trt:Capabilities>`), nil
	case "GetProfiles":
		var b strings.Builder
		for i := range profiles {
			b.WriteString(d.profile("trt:Profiles", i))
		}
		return resp(b.String()), nil
	case "GetProfile":
		i, err := profileIndex(c.op.text("ProfileToken"))
		if err != nil {
			return "", err
		}
		return resp(d.profile("trt:Profile", i)), nil
	case "GetVideoSources":
		return resp(fmt.Sprintf(`<trt:VideoSources token="%s"><tt:Framerate>%d</tt:Framerate>%s</trt:VideoSources>`, sourceToken, d.FPS, d.resolution("tt:Resolution"))), nil
	case "GetVideoSourceConfigurations", "GetCompatibleVideoSourceConfigurations":
		return resp(d.sourceConfig("trt:Configurations")), nil
	case "GetVideoSourceConfiguration":
		if c.op.text("ConfigurationToken") != sourceConfigToken {
			return "", noConfig()
		}
		return resp(d.sourceConfig("trt:Configuration")), nil
	case "GetVideoEncoderConfigurations", "GetCompatibleVideoEncoderConfigurations":
		var b strings.Builder
		for i := range profiles {
			b.WriteString(d.encoderConfig("trt:Configurations", i))
		}
		return resp(b.String()), nil
	case "GetVideoEncoderConfiguration":
		i, err := encoderIndex(c.op.text("ConfigurationToken"))
		if err != nil {
			return "", err
		}
		return resp(d.encoderConfig("trt:Configuration", i)), nil
	case "GetVideoEncoderConfigurationOptions":
		return resp(d.encoderOptions()), nil
	case "SetVideoEncoderConfiguration":
		if err := d.checkEncoder(c.op.at("Configuration")); err != nil {
			return "", err
		}
		return resp(""), nil
	case "GetStreamUri":
		i, err := profileIndex(c.op.text("ProfileToken"))
		if err != nil {
			return "", err
		}
		return resp(mediaURI("rtsp://" + net.JoinHostPort(c.host, strconv.Itoa(d.RTSPPort)) + profiles[i].path)), nil
	case "GetSnapshotUri":
		if _, err := profileIndex(c.op.text("ProfileToken")); err != nil {
			return "", err
		}
		return resp(mediaURI(d.url(c, snapshotPath))), nil
	case "GetAudioSources", "GetAudioSourceConfigurations", "GetAudioEncoderConfigurations", "GetAudioOutputs",
		"GetAudioOutputConfigurations", "GetAudioDecoderConfigurations", "GetVideoAnalyticsConfigurations", "GetMetadataConfigurations":
		return resp(""), nil // none
	case "SetSynchronizationPoint":
		return resp(""), nil // a keyframe is never far away
	}
	return "", unsupported(op)
}

func noConfig() *fault {
	return badRequest("no such configuration", "ter:InvalidArgVal", "ter:NoConfig")
}

func profileIndex(token string) (int, error) {
	for i, p := range profiles {
		if p.token == token {
			return i, nil
		}
	}
	return 0, badRequest("no such profile", "ter:InvalidArgVal", "ter:NoProfile")
}

func encoderIndex(token string) (int, error) {
	for i, p := range profiles {
		if p.encoder == token {
			return i, nil
		}
	}
	return 0, noConfig()
}

func mediaURI(u string) string {
	return "<trt:MediaUri>" + elem("tt:Uri", u) + "<tt:InvalidAfterConnect>false</tt:InvalidAfterConnect>" +
		"<tt:InvalidAfterReboot>false</tt:InvalidAfterReboot><tt:Timeout>PT0S</tt:Timeout></trt:MediaUri>"
}

func (d *Device) resolution(name string) string {
	return fmt.Sprintf("<%s><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></%s>", name, d.Width, d.Height, name)
}

func (d *Device) profile(name string, i int) string {
	p := profiles[i]
	return fmt.Sprintf(`<%s token="%s" fixed="true">`, name, p.token) + elem("tt:Name", p.name) +
		d.sourceConfig("tt:VideoSourceConfiguration") + d.encoderConfig("tt:VideoEncoderConfiguration", i) + "</" + name + ">"
}

func (d *Device) sourceConfig(name string) string {
	return fmt.Sprintf(`<%s token="%s"><tt:Name>Screen</tt:Name><tt:UseCount>%d</tt:UseCount><tt:SourceToken>%s</tt:SourceToken>`+
		`<tt:Bounds x="0" y="0" width="%d" height="%d"/></%s>`, name, sourceConfigToken, len(profiles), sourceToken, d.Width, d.Height, name)
}

// quality is a formality: the encoder has one setting.
const quality = 5

func (d *Device) encoderConfig(name string, i int) string {
	p := profiles[i]
	return fmt.Sprintf(`<%s token="%s">`, name, p.encoder) + elem("tt:Name", p.name) + "<tt:UseCount>1</tt:UseCount><tt:Encoding>H264</tt:Encoding>" +
		d.resolution("tt:Resolution") + elem("tt:Quality", quality) +
		fmt.Sprintf("<tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl>", d.FPS, d.BitrateKbps) +
		fmt.Sprintf("<tt:H264><tt:GovLength>%d</tt:GovLength><tt:H264Profile>%s</tt:H264Profile></tt:H264>", d.GOP, d.H264Profile()) +
		"<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address><tt:Port>0</tt:Port><tt:TTL>0</tt:TTL><tt:AutoStart>false</tt:AutoStart></tt:Multicast>" +
		"<tt:SessionTimeout>PT60S</tt:SessionTimeout></" + name + ">"
}

func (d *Device) encoderOptions() string {
	span := func(name string, v int) string {
		return fmt.Sprintf("<tt:%s><tt:Min>%d</tt:Min><tt:Max>%d</tt:Max></tt:%s>", name, v, v, name)
	}
	h264 := d.resolution("tt:ResolutionsAvailable") + span("GovLengthRange", d.GOP) + span("FrameRateRange", d.FPS) +
		span("EncodingIntervalRange", 1) + elem("tt:H264ProfilesSupported", d.H264Profile())
	return "<trt:Options>" + span("QualityRange", quality) + "<tt:H264>" + h264 + "</tt:H264>" +
		"<tt:Extension><tt:H264>" + h264 + span("BitrateRange", d.BitrateKbps) + "</tt:H264></tt:Extension></trt:Options>"
}

// checkEncoder accepts a configuration that asks for what the camera
// already does and refuses any other.
func (d *Device) checkEncoder(cfg *node) error {
	if _, err := encoderIndex(cfg.attr("token")); err != nil {
		return err
	}
	for _, f := range []struct {
		what string
		path []string
		have int
	}{
		{"width", []string{"Resolution", "Width"}, d.Width},
		{"height", []string{"Resolution", "Height"}, d.Height},
		{"quality", []string{"Quality"}, quality},
		{"frame rate", []string{"RateControl", "FrameRateLimit"}, d.FPS},
		{"encoding interval", []string{"RateControl", "EncodingInterval"}, 1},
		{"bit rate", []string{"RateControl", "BitrateLimit"}, d.BitrateKbps},
		{"keyframe interval", []string{"H264", "GovLength"}, d.GOP},
	} {
		v := cfg.text(f.path...)
		if n, err := strconv.ParseFloat(v, 64); v != "" && (err != nil || n != float64(f.have)) {
			return d.fixed(f.what, v, strconv.Itoa(f.have))
		}
	}
	if v := cfg.text("Encoding"); v != "" && v != "H264" {
		return d.fixed("encoding", v, "H264")
	}
	if v := cfg.text("H264", "H264Profile"); v != "" && v != d.H264Profile() {
		return d.fixed("H.264 profile", v, d.H264Profile())
	}
	return nil
}

func (d *Device) fixed(what, want, have string) error {
	d.logOnce("encoder", "ONVIF: refused to change the %s from %s to %s: change it in camera.conf", what, have, want)
	return badRequest("the "+what+" is fixed at "+have, "ter:InvalidArgVal", "ter:ConfigModify")
}
