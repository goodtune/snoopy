package camera

import (
	"context"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	avahiDest  = "org.freedesktop.Avahi"
	avahiGroup = "org.freedesktop.Avahi.EntryGroup"
	// Avahi's entry group states (avahi-common/defs.h).
	avahiCollision = 3
)

// advertise announces the camera on the local network as _snoopy._tcp, which
// snoopy-hub looks for, until ctx is done. Without Avahi it keeps trying:
// the hub can also be given the address.
func advertise(ctx context.Context, name string, port, rtspPort int, version string, logf func(string, ...any)) {
	last := ""
	for n := 1; ; {
		as := name
		if n > 1 {
			as = fmt.Sprintf("%s (%d)", name, n)
		}
		collision, err := publish(ctx, as, port, rtspPort, version)
		if ctx.Err() != nil {
			return
		}
		if collision {
			n++
			continue
		}
		if msg := err.Error(); msg != last {
			logf("not announced to snoopy-hub (%s); trying again every minute", msg)
			last = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// publish announces the camera as name and returns when that ends.
func publish(ctx context.Context, name string, port, rtspPort int, version string) (collision bool, err error) {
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
	var txt [][]byte
	for _, s := range []string{"ver=" + version, "proto=http", "path=/", "sse=/sse/image", "camera=1", "auth=digest", fmt.Sprintf("rtsp=%d", rtspPort)} {
		txt = append(txt, []byte(s))
	}
	const all = int32(-1)                                                                                                                     // every interface, IPv4 and IPv6
	if err := group.Call(avahiGroup+".AddService", 0, all, all, uint32(0), name, "_snoopy._tcp", "", "", uint16(port), txt).Err; err != nil { //nolint:gosec // validated
		if e, ok := err.(dbus.Error); ok && e.Name == "org.freedesktop.Avahi.CollisionError" { //nolint:errorlint // not wrapped
			return true, err
		}
		return false, err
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
