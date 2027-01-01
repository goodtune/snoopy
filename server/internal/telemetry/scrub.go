package telemetry

import (
	"net/netip"
	"os"
	"path"
	"regexp"
	"strings"
)

var (
	urls = regexp.MustCompile(`\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	// failedPath finds the path in an error of package os, which may contain
	// spaces: "open /home/x/a b.webm: permission denied".
	failedPath = regexp.MustCompile(`\b(access|chmod|create|createtemp|link|lstat|mkdir|open|openat|read|readdir|remove|rename|stat|statfs|symlink|sync|truncate|unlinkat|write) (~?/.*?): `)
	absPath    = regexp.MustCompile(`(^|[\s"'=(\[,:>])~?(/[^\s"'(),:;\]<>]+)`)
	// address finds what may be an IP address, with a port or a zone.
	address    = regexp.MustCompile(`\[[0-9A-Fa-f:.]+(?:%[0-9A-Za-z._-]+)?\](?::\d+)?|[0-9A-Fa-f:.]*[.:][0-9A-Fa-f:.]+(?:%[0-9A-Za-z._-]+)?`)
	homeDir, _ = os.UserHomeDir()
)

// scrub removes from text what must not leave the computer, because much of
// it comes from errors of the system and of libraries: URLs and IP addresses
// go, and of a file's path only the last element is left.
func scrub(s string) string {
	if !strings.ContainsAny(s, "/.:") {
		return s
	}
	s = urls.ReplaceAllString(s, "<url>")
	if len(homeDir) > 1 { // may contain spaces
		s = strings.ReplaceAll(s, homeDir+"/", "~/")
	}
	s = failedPath.ReplaceAllStringFunc(s, func(m string) string {
		p := failedPath.FindStringSubmatch(m)
		return p[1] + " " + path.Base(p[2]) + ": "
	})
	s = absPath.ReplaceAllStringFunc(s, func(m string) string {
		p := absPath.FindStringSubmatch(m)
		return p[1] + path.Base(p[2])
	})
	return address.ReplaceAllStringFunc(s, func(m string) string {
		tail := m[len(strings.TrimRight(m, ".:")):]
		a := strings.TrimSuffix(m, tail)
		if _, err := netip.ParseAddrPort(a); err == nil {
			return "<address>" + tail
		}
		if _, err := netip.ParseAddr(strings.Trim(a, "[]")); err == nil {
			return "<address>" + tail
		}
		return m
	})
}
