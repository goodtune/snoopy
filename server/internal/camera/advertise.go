package camera

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	avahiDest  = "org.freedesktop.Avahi"
	avahiGroup = "org.freedesktop.Avahi.EntryGroup"
	// Avahi's entry group states (avahi-common/defs.h).
	avahiCollision = 3
)

// dnssdService is one service the camera announces.
type dnssdService struct {
	typ  string
	port int
	txt  []string
}

// services decides what to announce on the local network, given the address
// the RTSP server listens on.
//
//   - _snoopy._tcp is what snoopy-hub looks for.
//   - _rtsp._tcp is what VLC lists under Local Network. Its Avahi module
//     appends the TXT record path to rtsp://host:port; its own mDNS module, on
//     other systems, ignores TXT records and opens the bare rtsp://address:port.
//     The RTSP server answers at any path. It is left out if nobody else on
//     the network could connect.
func services(cfg Config, rtsp net.Addr, version string) []dnssdService {
	if !cfg.Discovery {
		return nil
	}
	all := []dnssdService{{"_snoopy._tcp", cfg.ONVIFPort, []string{
		"ver=" + version, "proto=http", "path=/", "sse=/sse/image", "camera=1", "auth=digest", fmt.Sprintf("rtsp=%d", cfg.RTSPPort),
	}}}
	if a, ok := rtsp.(*net.TCPAddr); ok && !a.IP.IsLoopback() {
		all = append(all, dnssdService{"_rtsp._tcp", a.Port, []string{"path=/"}})
	}
	return all
}

// advertise announces the services under one name until ctx is done. Without
// Avahi it keeps trying: the hub and VLC can also be given the address.
func advertise(ctx context.Context, name string, all []dnssdService, log *slog.Logger) {
	last := ""
	for n := 1; ; {
		as := name
		if n > 1 {
			as = fmt.Sprintf("%s (%d)", name, n)
		}
		collision, err := publish(ctx, as, all)
		if ctx.Err() != nil {
			return
		}
		if collision {
			n++
			continue
		}
		if msg := err.Error(); msg != last {
			log.Warn(fmt.Sprintf("not announced on the local network (%s); trying again every minute", msg))
			last = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// publish announces the services as name and returns when that ends. They are
// one entry group, so they are there, and collide, together.
func publish(ctx context.Context, name string, all []dnssdService) (collision bool, err error) {
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }() // which withdraws it
	var path dbus.ObjectPath
	if err := conn.Object(avahiDest, "/").Call("org.freedesktop.Avahi.Server.EntryGroupNew", 0).Store(&path); err != nil {
		return false, err
	}
	group := conn.Object(avahiDest, path)
	const unspec = int32(-1) // every interface, IPv4 and IPv6
	for _, sv := range all {
		var txt [][]byte
		for _, t := range sv.txt {
			txt = append(txt, []byte(t))
		}
		if err := group.Call(avahiGroup+".AddService", 0, unspec, unspec, uint32(0), name, sv.typ, "", "", uint16(sv.port), txt).Err; err != nil { //nolint:gosec // validated
			if e, ok := err.(dbus.Error); ok && e.Name == "org.freedesktop.Avahi.CollisionError" { //nolint:errorlint // not wrapped
				return true, err
			}
			return false, err
		}
	}
	if err := group.Call(avahiGroup+".Commit", 0).Err; err != nil {
		return false, err
	}
	// Avahi forgets the entry when it restarts, so look from time to time.
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(30 * time.Second):
		}
		var state int32
		if err := group.Call(avahiGroup+".GetState", 0).Store(&state); err != nil {
			return false, err
		}
		switch {
		case state == avahiCollision:
			return true, nil
		case state > avahiCollision:
			return false, fmt.Errorf("avahi reports state %d", state)
		}
	}
}
