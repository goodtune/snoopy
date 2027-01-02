package archive

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// DownloadPath is where a Links' addresses lead. Whoever mounts it must not ask
// for anything else to sign in with.
const DownloadPath = Prefix + "download"

// LinkTime is how long an address from Links is good for.
const LinkTime = 10 * time.Minute

// Links makes addresses that give access to one video for a short time without
// signing in, for a client that can open an address but not sign in. The key
// is made anew each time the program starts, so that older ones are void then.
type Links struct {
	key [32]byte
	now func() time.Time
}

// NewLinks returns a Links with a key of its own.
func NewLinks() *Links {
	l := &Links{now: time.Now}
	_, _ = rand.Read(l.key[:])
	return l
}

func (l *Links) sign(v url.Values) string {
	m := hmac.New(sha256.New, l.key[:])
	_, _ = m.Write([]byte(v.Encode())) // sorted and escaped: there is one way to read it
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Make returns an address, from the path on, for just this clip of a camera.
// camera is "" on a camera itself.
func (l *Links) Make(camera string, c Clip) (path string, expires time.Time) {
	expires = l.now().Add(LinkTime).Truncate(time.Second).UTC()
	v := url.Values{
		"from": {FormatTime(c.Start)}, "to": {FormatTime(c.End)}, "user": {c.User},
		"expires": {strconv.FormatInt(expires.Unix(), 10)},
	}
	if camera != "" {
		v.Set("camera", camera)
	}
	v.Set("signature", l.sign(v))
	return DownloadPath + "?" + v.Encode(), expires
}

var errLink = Errorf(http.StatusForbidden, "this address is not valid, or not any more: ask for a new one")

// Check returns what an address is for.
func (l *Links) Check(v url.Values) (camera string, q Query, err error) {
	signature := v.Get("signature")
	v.Del("signature")
	if !hmac.Equal([]byte(signature), []byte(l.sign(v))) {
		return "", q, errLink
	}
	sec, err := strconv.ParseInt(v.Get("expires"), 10, 64)
	if err != nil || !l.now().Before(time.Unix(sec, 0)) {
		return "", q, errLink
	}
	// The span was checked when the address was made; it may be longer than
	// the limit by what comes before the first keyframe.
	q, err = NewQuery(v.Get("from"), v.Get("to"), v.Get("user"), MaxList)
	return v.Get("camera"), q, err
}

// Download serves the addresses, each with the handler that pick returns for its
// camera.
func (l *Links) Download(w http.ResponseWriter, r *http.Request, pick func(ctx context.Context, camera string) (*Handler, error)) {
	Private(w)
	camera, q, err := l.Check(r.URL.Query())
	if err == nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		err = Errorf(http.StatusMethodNotAllowed, "the archive can only be read")
	}
	var h *Handler
	if err == nil {
		h, err = pick(r.Context(), camera)
	}
	if err == nil {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		err = h.ServeVideo(w, r, q)
	}
	if err != nil {
		h.fail(r.Context(), w, err)
	}
}
