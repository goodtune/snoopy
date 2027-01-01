package onvif

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var discoveryGroup = &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 3702}

// Discover answers WS-Discovery probes on the local network until ctx is
// done. A video recorder on another network cannot find a camera this way
// and is given its address instead, so failing to listen is not an error.
func (d *Device) Discover(ctx context.Context) {
	for {
		err := d.discover(ctx)
		if ctx.Err() != nil {
			return
		}
		d.logOnce("discovery", "ONVIF discovery unavailable, trying again every 30s: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (d *Device) discover(ctx context.Context) error {
	conn, err := net.ListenMulticastUDP("udp4", nil, discoveryGroup)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	buf := make([]byte, 16<<10)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return err
		}
		local := sourceIP(from)
		if local == "" {
			continue
		}
		if reply := d.probeMatch(buf[:n], local); reply != nil {
			_, _ = conn.WriteToUDP(reply, from)
		}
	}
}

// sourceIP is the address this computer uses to reach a.
func sourceIP(a *net.UDPAddr) string {
	c, err := net.DialUDP("udp4", nil, a) // sends nothing
	if err != nil {
		return ""
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// probeMatch answers a Probe for any device, a Device or a
// NetworkVideoTransmitter; nil for anything else.
func (d *Device) probeMatch(msg []byte, host string) []byte {
	var env node
	if xml.NewDecoder(bytes.NewReader(msg)).Decode(&env) != nil {
		return nil
	}
	probe := env.at("Body", "Probe")
	if probe == nil {
		return nil
	}
	if types := probe.text("Types"); types != "" && !strings.Contains(types, "NetworkVideoTransmitter") && !strings.Contains(types, "Device") {
		return nil
	}
	addr := "http://" + net.JoinHostPort(host, strconv.Itoa(d.HTTPPort)) + devicePath
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"`+
		` xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery"`+
		` xmlns:dn="http://www.onvif.org/ver10/network/wsdl" xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Header>`+
		`<a:MessageID>urn:uuid:%s</a:MessageID><a:RelatesTo>%s</a:RelatesTo>`+
		`<a:To>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:To>`+
		`<a:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/ProbeMatches</a:Action></s:Header>`+
		`<s:Body><d:ProbeMatches><d:ProbeMatch><a:EndpointReference><a:Address>urn:uuid:%s</a:Address></a:EndpointReference>`+
		`<d:Types>dn:NetworkVideoTransmitter tds:Device</d:Types><d:Scopes>%s</d:Scopes><d:XAddrs>%s</d:XAddrs>`+
		`<d:MetadataVersion>1</d:MetadataVersion></d:ProbeMatch></d:ProbeMatches></s:Body></s:Envelope>`,
		uuid.NewString(), esc(env.text("Header", "MessageID")), d.UUID, esc(strings.Join(d.scopes(), " ")), esc(addr))
}
