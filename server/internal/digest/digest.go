// Package digest implements the parts of HTTP Digest authentication (RFC
// 7616, MD5 with qop=auth, as cameras and video recorders speak it) that
// snoopy-camera's server and snoopy-hub's client share.
package digest

import (
	"crypto/md5" //nolint:gosec // HTTP Digest
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

func hash(parts ...string) string {
	h := md5.Sum([]byte(strings.Join(parts, ":"))) //nolint:gosec // HTTP Digest
	return hex.EncodeToString(h[:])
}

// Response computes the response of a request.
func Response(user, realm, password, method, uri, nonce, nc, cnonce string) string {
	return hash(hash(user, realm, password), nonce, nc, cnonce, "auth", hash(method, uri))
}

// Params parses the key=value and key="value" pairs after "Digest ".
func Params(s string) map[string]string {
	p := map[string]string{}
	for s = strings.TrimSpace(s); s != ""; {
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			v, rest, _ = strings.Cut(rest[1:], `"`)
			_, rest, _ = strings.Cut(rest, ",")
		} else {
			v, rest, _ = strings.Cut(rest, ",")
		}
		p[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		s = strings.TrimSpace(rest)
	}
	return p
}

// Transport signs in to servers that ask for it. It is for requests without
// a body.
type Transport struct {
	Base http.RoundTripper
	// Login returns the user name and password for a server (host:port).
	Login func(server string) (user, password string, ok bool)

	mu         sync.Mutex
	challenges map[string]map[string]string // last one of each server
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	server := req.URL.Host
	user, password, known := t.Login(server)
	if !known {
		return t.Base.RoundTrip(req)
	}
	t.mu.Lock()
	ch := t.challenges[server]
	t.mu.Unlock()
	resp, err := t.Base.RoundTrip(signed(req, ch, user, password))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	scheme, rest, _ := strings.Cut(resp.Header.Get("WWW-Authenticate"), " ")
	next := Params(rest)
	if !strings.EqualFold(scheme, "Digest") || next["nonce"] == "" || next["nonce"] == ch["nonce"] ||
		!strings.Contains(next["qop"], "auth") || next["algorithm"] != "" && !strings.EqualFold(next["algorithm"], "MD5") {
		return resp, nil
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	_ = resp.Body.Close()
	t.mu.Lock()
	if t.challenges == nil {
		t.challenges = map[string]map[string]string{}
	}
	t.challenges[server] = next
	t.mu.Unlock()
	return t.Base.RoundTrip(signed(req, next, user, password))
}

func signed(req *http.Request, ch map[string]string, user, password string) *http.Request {
	if ch == nil {
		return req
	}
	r := req.Clone(req.Context())
	var b [8]byte
	_, _ = rand.Read(b[:])
	cnonce, uri := hex.EncodeToString(b[:]), r.URL.RequestURI()
	const nc = "00000001"
	r.Header.Set("Authorization", fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", algorithm=MD5, qop=auth, nc=%s, cnonce="%s", response="%s"`,
		user, ch["realm"], ch["nonce"], uri, nc, cnonce, Response(user, ch["realm"], password, r.Method, uri, ch["nonce"], nc, cnonce)))
	return r
}
