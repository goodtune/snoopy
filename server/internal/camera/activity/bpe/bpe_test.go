package bpe

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestEncode(t *testing.T) {
	// A small vocabulary, in the older form of two files.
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
	if got, err := tok.Encode("xyz"); err == nil {
		t.Errorf("not in the vocabulary: %v", got)
	}
	if _, err := New(strings.NewReader(`{"a": 1}`), strings.NewReader("")); err == nil {
		t.Error("vocabulary without the special tokens accepted")
	}
}

// The files in testdata are excerpts of two published tokenizer.json of CLIP
// models (MIT), with everything that the texts in ids.json need. They write
// merges differently. The numbers are from Hugging Face's tokenizers library.
func TestKnownTokens(t *testing.T) {
	b, err := os.ReadFile("testdata/ids.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]int64
	if err := json.Unmarshal(b, &want); err != nil || len(want) < 30 {
		t.Fatal(len(want), err)
	}
	for _, name := range []string{"pairs.json", "strings.json"} {
		f, err := os.Open("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := FromJSON(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(name, err)
		}
		for text, ids := range want {
			if got, err := tok.Encode(text); err != nil || !reflect.DeepEqual(got, ids) {
				t.Errorf("%s: %q: %v, %v; want %v", name, text, got, err, ids)
			}
		}
	}
}

func TestJSONVariants(t *testing.T) {
	const (
		pre   = `"pre_tokenizer":{"type":"Sequence","pretokenizers":[{"type":"Split","pattern":{"Regex":"[^\\s]+"},"behavior":"Removed","invert":true},{"type":"ByteLevel","add_prefix_space":false}]}`
		post  = `"post_processor":{"type":"TemplateProcessing","single":[{"SpecialToken":{"id":"[S]"}},{"Sequence":{"id":"A"}},{"SpecialToken":{"id":"[E]"}}]}`
		model = `"model":{"type":"BPE","end_of_word_suffix":"</w>","vocab":{"A":1,"b</w>":2,"Ab</w>":3,"a":4,"ab</w>":5},"merges":[["A","b</w>"],["a","b</w>"]]}`
		added = `"added_tokens":[{"id":10,"content":"[S]"},{"id":11,"content":"[E]"}]`
		lower = `"normalizer":{"type":"Lowercase"}`
	)
	join := func(s ...string) string { return "{" + strings.Join(s, ",") + "}" }
	for name, c := range map[string]struct {
		file string
		want []int64
	}{
		"case matters": {join(pre, post, model, added), []int64{10, 3, 11}},
		"lower case":   {join(pre, post, model, added, lower), []int64{10, 5, 11}},
	} {
		tok, err := FromJSON(strings.NewReader(c.file))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got, err := tok.Encode("Ab"); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, %v; want %v", name, got, err, c.want)
		}
	}
	for name, file := range map[string]string{
		"nothing":            `{}`,
		"not JSON":           `<html>`,
		"another model":      join(pre, post, added, `"model":{"type":"Unigram","vocab":[["a",0]]}`),
		"another normalizer": join(pre, post, model, added, `"normalizer":{"type":"BertNormalizer"}`),
		"another splitter":   join(post, model, added, `"pre_tokenizer":{"type":"Whitespace"}`),
		"no start and end":   join(pre, model, added),
		"no end":             join(pre, model, added, `"post_processor":{"type":"TemplateProcessing","single":[{"SpecialToken":{"id":"[S]"}},{"Sequence":{"id":"A"}}]}`),
		"odd merge":          join(pre, post, added, `"model":{"type":"BPE","vocab":{"a":1},"merges":[["a"]]}`),
	} {
		if _, err := FromJSON(strings.NewReader(file)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
