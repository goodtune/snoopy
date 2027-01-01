package camera

import (
	"context"
	"crypto/md5" //nolint:gosec // RTSP digest
	"fmt"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

func TestServices(t *testing.T) {
	hub := dnssdService{"_snoopy._tcp", 8000, []string{"ver=1.2.3", "proto=http", "path=/", "sse=/sse/image", "camera=1", "auth=digest", "rtsp=8555"}}
	vlc := dnssdService{"_rtsp._tcp", 8555, []string{"path=/"}}
	tcp := func(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 8555} }
	for name, tt := range map[string]struct {
		discovery bool
		rtsp      net.Addr
		want      []dnssdService
	}{
		"every address":    {true, tcp("0.0.0.0"), []dnssdService{hub, vlc}},
		"every address, 6": {true, tcp("::"), []dnssdService{hub, vlc}},
		"one address":      {true, tcp("192.0.2.20"), []dnssdService{hub, vlc}},
		"loopback":         {true, tcp("127.0.0.1"), []dnssdService{hub}},
		"loopback, 6":      {true, tcp("::1"), []dnssdService{hub}},
		"no RTSP":          {true, nil, []dnssdService{hub}},
		"discovery off":    {false, tcp("0.0.0.0"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Discovery = tt.discovery
			if got := services(cfg, tt.rtsp, "1.2.3"); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("services = %v, want %v", got, tt.want)
			}
		})
	}
}

// testRTSP is the camera's RTSP server with a stream, without an encoder.
func testRTSP(t *testing.T) (port int) {
	t.Helper()
	return testRTSPWith(t, testInstruments(t))
}

func testRTSPWith(t *testing.T, in *instruments) (port int) {
	t.Helper()
	port = freePort(t)
	s, err := startRTSP("127.0.0.1", port, "viewer", "hunter2", in)
	if err != nil {
		t.Fatal(err)
	}
	// Parameters of a 640x360 stream and something like a keyframe.
	key := accessUnit{key: true, nals: [][]byte{
		{0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xa0, 0x2f, 0xf9, 0x70, 0x11, 0x00, 0x00, 0x03, 0x00, 0x01, 0x00, 0x00, 0x03, 0x00, 0x32, 0x0f, 0x16, 0x2d, 0x96},
		{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
		{0x65, 0x88, 0x84, 0x00, 0x10},
	}}
	s.publish(key)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for ctx.Err() == nil {
			s.publish(key)
			time.Sleep(20 * time.Millisecond)
		}
	})
	t.Cleanup(func() { cancel(); wg.Wait(); s.close() })
	return port
}

// VLC opens what it finds over mDNS without a path or at "/", depending on the
// system; video recorders use the path from ONVIF's GetStreamUri.
func TestRTSPPaths(t *testing.T) {
	port := testRTSP(t)
	for _, path := range []string{"", "/", "/main", "/sub"} {
		t.Run("path "+path, func(t *testing.T) {
			play := func(password string) error {
				u, err := base.ParseURL(fmt.Sprintf("rtsp://viewer:%s@127.0.0.1:%d%s", password, port, path))
				if err != nil {
					t.Fatal(err)
				}
				tcp := gortsplib.ProtocolTCP
				c := gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &tcp}
				if err := c.Start(); err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				desc, _, err := c.Describe(u)
				if err != nil {
					return fmt.Errorf("DESCRIBE: %w", err)
				}
				if err := c.SetupAll(desc.BaseURL, desc.Medias); err != nil {
					return fmt.Errorf("SETUP: %w", err)
				}
				got := make(chan struct{}, 1)
				c.OnPacketRTPAny(func(*description.Media, format.Format, *rtp.Packet) {
					select {
					case got <- struct{}{}:
					default:
					}
				})
				if _, err := c.Play(nil); err != nil {
					return fmt.Errorf("PLAY: %w", err)
				}
				select {
				case <-got:
					return nil
				case <-time.After(5 * time.Second):
					return fmt.Errorf("no video")
				}
			}
			if err := play("hunter2"); err != nil {
				t.Error(err)
			}
			if err := play("wrong"); err == nil {
				t.Error("played with a wrong password")
			}
		})
	}
}

// The same on the wire, in case the client library tidies its URLs: the
// digest covers the URL exactly as the player wrote it.
func TestRTSPBareURL(t *testing.T) {
	port := testRTSP(t)
	for _, path := range []string{"", "/"} {
		url := fmt.Sprintf("rtsp://127.0.0.1:%d%s", port, path)
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		describe := func(seq int, header string) string {
			if _, err := fmt.Fprintf(conn, "DESCRIBE %s RTSP/1.0\r\nCSeq: %d\r\nAccept: application/sdp\r\n%s\r\n", url, seq, header); err != nil {
				t.Fatal(err)
			}
			b := make([]byte, 8192)
			n, err := conn.Read(b)
			if err != nil {
				t.Fatal(err)
			}
			return string(b[:n])
		}
		field := func(s, name string) string {
			_, s, _ = strings.Cut(s, name+`="`)
			s, _, _ = strings.Cut(s, `"`)
			return s
		}
		r := describe(1, "")
		realm, nonce := field(r, "realm"), field(r, "nonce")
		if !strings.HasPrefix(r, "RTSP/1.0 401 ") || !strings.Contains(r, "Digest ") || nonce == "" {
			t.Fatalf("%s without a sign-in:\n%s", url, r)
		}
		md := func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) } //nolint:gosec // RTSP digest
		response := md(md("viewer:"+realm+":hunter2") + ":" + nonce + ":" + md("DESCRIBE:"+url))
		r = describe(2, fmt.Sprintf("Authorization: Digest username=\"viewer\", realm=\"%s\", nonce=\"%s\", uri=\"%s\", response=\"%s\"\r\n", realm, nonce, url, response))
		if !strings.HasPrefix(r, "RTSP/1.0 200 ") {
			t.Errorf("%s:\n%s", url, r)
		}
	}
}
