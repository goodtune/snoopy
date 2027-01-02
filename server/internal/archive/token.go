package archive

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// User is the user name for signing in to a camera's archive with HTTP Digest.
// The password is the token.
const User = "archive"

// minToken is the shortest token. Nobody should be able to guess one, because
// there is no limit to the attempts.
const minToken = 24

var token68 = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// CheckToken says what is wrong with a token, without repeating it.
func CheckToken(s string) error {
	if len(s) < minToken || len(s) > 512 || !token68.MatchString(s) {
		return errors.New("must have at least 24 letters, digits or -._~+/ (make one with: openssl rand -hex 32)")
	}
	return nil
}

// Bearer reports whether r has "Authorization: Bearer" with secret, which is not
// empty. Both are hashed, so that not even the length shows in the time it takes.
func Bearer(r *http.Request, secret string) bool {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	got, want := sha256.Sum256([]byte(strings.TrimSpace(token))), sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1 && strings.EqualFold(scheme, "Bearer") && secret != ""
}
