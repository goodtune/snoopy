package bpe

import (
	"reflect"
	"strings"
	"testing"
)

func TestEncode(t *testing.T) {
	// A small vocabulary; gen-embeddings checks the real one against known
	// token numbers.
	tok, err := New(
		strings.NewReader(`{"<|startoftext|>": 0, "<|endoftext|>": 1, "a</w>": 2, "ab": 3, "abc</w>": 4, "c</w>": 5, "b": 6, "'s</w>": 7, "1</w>": 8, "Ã": 9, "©</w>": 10, "!!</w>": 11}`),
		strings.NewReader("#version: 0.2\na b\nab c</w>\n' s</w>\n! !</w>\n"))
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string][]int64{
		"":           {0, 1},
		"A  abc\na":  {0, 2, 4, 2, 1},
		"abc's 11!!": {0, 4, 7, 8, 8, 11, 1},
		"é":          {0, 9, 10, 1},
	} {
		if got, err := tok.Encode(text); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, %v; want %v", text, got, err, want)
		}
	}
	for _, text := range []string{"xyz", strings.Repeat("a ", Context)} {
		if got, err := tok.Encode(text); err == nil {
			t.Errorf("%.10q: %v", text, got)
		}
	}
	if _, err := New(strings.NewReader(`{"a": 1}`), strings.NewReader("")); err == nil {
		t.Error("vocabulary without the special tokens accepted")
	}
}
