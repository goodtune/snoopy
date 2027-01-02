package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
)

// What docs/camera.md says about the answers and the tokens was measured with
// exactly this text. Whoever changes it has to try it with the real model
// again, and then update the sums here and the figures there.
func TestPromptIsTheOneThatWasTried(t *testing.T) {
	sum := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	object := func(confidence bool) []byte {
		b, err := json.Marshal(schema(confidence))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, c := range map[string]struct {
		text []byte
		want string
	}{
		"system prompt":              {[]byte(systemPrompt), "5ee578aa64c2851121c3f6f3e48b45e83ec2e795eb59ca5b2fd0fec24e3706de"},
		"question":                   {[]byte(question), "470e61cc15da76f3164f8e74a77bf17fbdfc07f1efaeb7eade4151fb28adfb86"},
		"question with a confidence": {[]byte(questionConfidence), "02911818352c0365706222a581a32318284aa88b0716a9f280d4a16a7c8a1f49"},
		"schema":                     {object(false), "a6836373f6356e10cdba6f96fe8a16b99876c8aa9e6d4e32324ff6e6e38f6210"},
		"schema with a confidence":   {object(true), "bc2c7d8cdadbcc9698c4d569a896e0af26f55c9256df3227007cab599acdbe14"},
	} {
		if got := sum(c.text); got != c.want {
			t.Errorf("the %s has changed: SHA-256 %s, want %s", name, got, c.want)
		}
	}
}
