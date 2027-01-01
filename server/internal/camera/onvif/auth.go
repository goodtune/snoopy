package onvif

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // WS-UsernameToken's digest
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"snoopy/internal/digest"
)

const (
	realm = "snoopy-camera"
	// clockSkew is how far a WS-UsernameToken's time may be from ours, and
	// how long an HTTP Digest nonce lasts. A captured token can be used
	// again for that long; what it gives access to by SOAP is the camera's
	// description and motion state, never the picture, which needs HTTP or
	// RTSP Digest.
	clockSkew = 5 * time.Minute
)

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// tokenOK checks a WS-UsernameToken with a password digest (WS-Security
// UsernameToken Profile 1.0). A plain-text password is refused.
func (d *Device) tokenOK(header *node) (ok, present bool) {
	t := header.at("Security", "UsernameToken")
	if t == nil {
		return false, false
	}
	if !strings.HasSuffix(t.at("Password").attr("Type"), "#PasswordDigest") {
		return false, true
	}
	created := t.text("Created")
	at, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return false, true
	}
	if skew := d.now().Sub(at); skew > clockSkew || skew < -clockSkew {
		d.logOnce("skew", "ONVIF: refused a sign-in whose clock is %s away from this computer's", skew.Round(time.Second))
		return false, true
	}
	nonce, err := base64.StdEncoding.DecodeString(t.text("Nonce"))
	if err != nil {
		return false, true
	}
	h := sha1.New() //nolint:gosec // defined by the profile
	h.Write(nonce)
	h.Write([]byte(created + d.Password))
	want := base64.StdEncoding.EncodeToString(h.Sum(nil))
	return equal(t.text("Username"), d.User) && equal(t.text("Password"), want), true
}

func (d *Device) nonce(t time.Time) string {
	ts := strconv.FormatInt(t.Unix(), 16)
	m := hmac.New(sha256.New, d.nonceKey[:])
	m.Write([]byte(ts))
	return ts + "-" + hex.EncodeToString(m.Sum(nil)[:16])
}

func (d *Device) nonceOK(n string) bool {
	ts, _, _ := strings.Cut(n, "-")
	sec, err := strconv.ParseInt(ts, 16, 64)
	if err != nil {
		return false
	}
	t := time.Unix(sec, 0)
	age := d.now().Sub(t)
	return equal(n, d.nonce(t)) && age >= -time.Second && age < clockSkew
}

func (d *Device) challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Digest realm="%s", qop="auth", nonce="%s", algorithm=MD5`, realm, d.nonce(d.now())))
}

// digestOK checks HTTP Digest (RFC 7616, MD5 with qop=auth).
func (d *Device) digestOK(r *http.Request) (ok, present bool) {
	scheme, rest, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Digest") {
		return false, r.Header.Get("Authorization") != ""
	}
	p := digest.Params(rest)
	if p["uri"] != r.RequestURI || p["realm"] != realm || p["qop"] != "auth" || !d.nonceOK(p["nonce"]) {
		return false, true
	}
	want := digest.Response(d.User, realm, d.Password, r.Method, p["uri"], p["nonce"], p["nc"], p["cnonce"])
	return equal(p["username"], d.User) && equal(p["response"], want), true
}

// staleNonce reports whether a sign-in was refused only because it answers
// an old challenge: the client tries again with the new one.
func (d *Device) staleNonce(r *http.Request) bool {
	_, rest, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return !d.nonceOK(digest.Params(rest)["nonce"])
}
