package hub

import (
	"errors"
	"fmt"
	"strings"

	"snoopy/internal/hub/registry"
)

// CameraLogin is the sign-in for one desktop that runs snoopy-camera.
type CameraLogin struct {
	Desktop        string // its name or host, or "*" for any other
	User, Password string
}

// parseCameraLogins reads name=user:password,... Errors never contain a
// password.
func parseCameraLogins(s string) ([]CameraLogin, error) {
	var out []CameraLogin
	for i, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		desktop, login, ok := strings.Cut(f, "=")
		user, password, ok2 := strings.Cut(login, ":")
		desktop = strings.TrimSpace(desktop)
		if !ok || !ok2 || desktop == "" || user == "" || password == "" {
			return nil, fmt.Errorf("entry %d is not name=user:password", i+1)
		}
		if strings.ContainsAny(user, `"\\`) {
			return nil, errors.New("a user name must not contain \" or \\")
		}
		out = append(out, CameraLogin{desktop, user, password})
	}
	return out, nil
}

// findLogin returns the sign-in for the desktop at server (host:port).
func findLogin(logins []CameraLogin, known []registry.Service, server string) (user, password string, ok bool) {
	if len(logins) == 0 {
		return "", "", false
	}
	for _, s := range known {
		if s.DialAddr() != server {
			continue
		}
		host := strings.TrimSuffix(s.Host, ".")
		for _, l := range logins {
			if strings.EqualFold(l.Desktop, s.Name) || strings.EqualFold(l.Desktop, host) || strings.EqualFold(l.Desktop+".local", host) {
				return l.User, l.Password, true
			}
		}
		for _, l := range logins {
			if l.Desktop == "*" {
				return l.User, l.Password, true
			}
		}
	}
	return "", "", false
}
