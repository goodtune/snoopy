package telemetry

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// docs/telemetry.md is the list of what is sent.
func TestEveryNameIsDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/telemetry.md")
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`"(snoopy\.[a-z0-9_.]+[a-z])"`)
	found := 0
	err = filepath.WalkDir("../..", func(path string, _ os.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path) //nolint:gosec // our own sources
		for _, m := range name.FindAllSubmatch(src, -1) {
			if string(m[1]) == "snoopy.service" { // the unit
				continue
			}
			if found++; !bytes.Contains(doc, []byte("`"+string(m[1])+"`")) {
				t.Errorf("%s: %s is not in docs/telemetry.md", filepath.Base(path), m[1])
			}
		}
		return err
	})
	if err != nil || found < 40 {
		t.Errorf("%d names found, %v", found, err)
	}
}
