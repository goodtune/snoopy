// Package bpe is the tokenizer of CLIP's text encoders (byte pair encoding).
// Only the preparation of a model directory needs it; the camera does not.
package bpe

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
)

const (
	startToken = "<|startoftext|>"
	endToken   = "<|endoftext|>"
	wordEnd    = "</w>"
)

var words = regexp.MustCompile(`'s|'t|'re|'ve|'m|'ll|'d|\p{L}+|\p{N}|[^\s\p{L}\p{N}]+`)

// Tokenizer holds a vocabulary.
type Tokenizer struct {
	// LowerCase means that text is lower-cased first.
	LowerCase bool

	ids        map[string]int64
	ranks      map[[2]string]int
	bytes      [256]string
	words      *regexp.Regexp
	suffix     string // of a word's last part
	start, end int64
}

func newTokenizer(ids map[string]int64) *Tokenizer {
	return &Tokenizer{LowerCase: true, ids: ids, ranks: map[[2]string]int{}, bytes: byteRunes(), words: words, suffix: wordEnd}
}

// ends finds the start and end tokens by CLIP's names for them.
func (t *Tokenizer) ends() error {
	var a, b bool
	t.start, a = t.ids[startToken]
	t.end, b = t.ids[endToken]
	if !a || !b {
		return fmt.Errorf("vocabulary without %s and %s", startToken, endToken)
	}
	return nil
}

// New reads vocab.json and merges.txt as published with CLIP models.
func New(vocab, merges io.Reader) (*Tokenizer, error) {
	t := newTokenizer(nil)
	if err := json.NewDecoder(vocab).Decode(&t.ids); err != nil {
		return nil, fmt.Errorf("vocabulary: %w", err)
	}
	if err := t.ends(); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(merges)
	for sc.Scan() {
		if !strings.HasPrefix(sc.Text(), "#version") {
			t.merge(strings.Cut(sc.Text(), " "))
		}
	}
	return t, sc.Err()
}

func (t *Tokenizer) merge(a, b string, ok bool) {
	if ok {
		t.ranks[[2]string{a, b}] = len(t.ranks)
	}
}

// step is a normalizer, pre-tokenizer or post-processor of tokenizer.json.
type step struct {
	Type          string `json:"type"`
	Normalizers   []step `json:"normalizers"`
	PreTokenizers []step `json:"pretokenizers"`

	// Replace and Split
	Pattern struct {
		Regex string `json:"Regex"`
	} `json:"pattern"`
	Content  string `json:"content"`
	Behavior string `json:"behavior"`
	Invert   bool   `json:"invert"`
	// ByteLevel
	AddPrefixSpace bool `json:"add_prefix_space"`
	// RobertaProcessing: [token, number]
	Sep, Cls []any
	// TemplateProcessing
	Single []struct {
		SpecialToken *struct {
			ID string `json:"id"`
		} `json:"SpecialToken"`
	} `json:"single"`
}

// FromJSON reads Hugging Face's tokenizer.json. What it describes has to be
// the kind of tokenizer that CLIP has, and anything that would be done
// differently here is an error, never ignored.
func FromJSON(r io.Reader) (*Tokenizer, error) {
	var f struct {
		AddedTokens []struct {
			ID      int64  `json:"id"`
			Content string `json:"content"`
		} `json:"added_tokens"`
		Normalizer    *step `json:"normalizer"`
		PreTokenizer  *step `json:"pre_tokenizer"`
		PostProcessor *step `json:"post_processor"`
		Model         struct {
			Type   string            `json:"type"`
			Prefix string            `json:"continuing_subword_prefix"`
			Suffix string            `json:"end_of_word_suffix"`
			Vocab  json.RawMessage   `json:"vocab"`
			Merges []json.RawMessage `json:"merges"`
		} `json:"model"`
	}
	if err := json.NewDecoder(r).Decode(&f); err != nil {
		return nil, fmt.Errorf("tokenizer.json: %w", err)
	}
	// Files that leave out the type are BPE, too; others say what they are.
	if t := f.Model.Type; t != "" && t != "BPE" || f.Model.Prefix != "" {
		return nil, fmt.Errorf("unsupported tokenizer model %q: only CLIP's byte pair encoding is", t)
	}
	t := newTokenizer(nil)
	t.suffix, t.LowerCase = f.Model.Suffix, false
	if err := json.Unmarshal(f.Model.Vocab, &t.ids); err != nil {
		return nil, fmt.Errorf("tokenizer.json: vocabulary: %w", err)
	}
	if len(t.ids) == 0 {
		return nil, errors.New("tokenizer.json has no vocabulary")
	}
	for _, a := range f.AddedTokens {
		t.ids[a.Content] = a.ID
	}
	for _, m := range f.Model.Merges { // "a b" or ["a", "b"]
		var pair []string
		var s string
		if json.Unmarshal(m, &s) == nil {
			t.merge(strings.Cut(s, " "))
		} else if err := json.Unmarshal(m, &pair); err == nil && len(pair) == 2 {
			t.merge(pair[0], pair[1], true)
		} else {
			return nil, fmt.Errorf("tokenizer.json: merge %s", m)
		}
	}
	if err := errors.Join(t.normalizer(f.Normalizer), t.preTokenizer(f.PreTokenizer), t.postProcessor(f.PostProcessor)); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Tokenizer) normalizer(s *step) error {
	if s == nil {
		return nil
	}
	switch {
	case s.Type == "Sequence":
		for i := range s.Normalizers {
			if err := t.normalizer(&s.Normalizers[i]); err != nil {
				return err
			}
		}
	case s.Type == "Lowercase":
		t.LowerCase = true
	case s.Type == "NFC": // the descriptions of the activities are plain ASCII
	case s.Type == "Replace" && s.Pattern.Regex == `\s+` && s.Content == " ": // whitespace only separates words
	default:
		return fmt.Errorf("unsupported tokenizer normalizer %q", s.Type)
	}
	return nil
}

func (t *Tokenizer) preTokenizer(s *step) error {
	var steps []step
	if s != nil {
		if steps = s.PreTokenizers; s.Type != "Sequence" {
			steps = []step{*s}
		}
	}
	if len(steps) != 2 || steps[0].Type != "Split" || !steps[0].Invert || steps[0].Behavior != "Removed" ||
		steps[1].Type != "ByteLevel" || steps[1].AddPrefixSpace {
		return errors.New("unsupported tokenizer pre-tokenizer: only CLIP's (Split, ByteLevel) is")
	}
	var err error
	if t.words, err = regexp.Compile(steps[0].Pattern.Regex); err != nil {
		return fmt.Errorf("tokenizer pattern: %w", err)
	}
	return nil
}

func (t *Tokenizer) postProcessor(s *step) error {
	switch {
	case s == nil:
		return t.ends()
	case s.Type == "RobertaProcessing" && len(s.Cls) == 2 && len(s.Sep) == 2:
		a, okA := s.Cls[1].(float64)
		b, okB := s.Sep[1].(float64)
		if okA && okB {
			t.start, t.end = int64(a), int64(b)
			return nil
		}
	case s.Type == "TemplateProcessing" && len(s.Single) == 3 &&
		s.Single[0].SpecialToken != nil && s.Single[1].SpecialToken == nil && s.Single[2].SpecialToken != nil:
		var okA, okB bool
		t.start, okA = t.ids[s.Single[0].SpecialToken.ID]
		t.end, okB = t.ids[s.Single[2].SpecialToken.ID]
		if okA && okB {
			return nil
		}
	}
	return fmt.Errorf("unsupported tokenizer post-processor %q: a start and an end token are expected", s.Type)
}

// byteRunes gives every byte a printable character, as in GPT-2.
func byteRunes() (m [256]string) {
	next := rune(256)
	for b := range 256 {
		r := rune(b)
		if b < '!' || b > '~' && b < 0xa1 || b == 0xad {
			r = next
			next++
		}
		m[b] = string(r)
	}
	return m
}

// Encode returns text's tokens between the start and end tokens.
func (t *Tokenizer) Encode(text string) ([]int64, error) {
	if t.LowerCase {
		text = strings.ToLower(text)
	}
	out := []int64{t.start}
	for _, w := range t.words.FindAllString(text, -1) {
		for _, p := range t.split(w) {
			id, ok := t.ids[p]
			if !ok {
				return nil, fmt.Errorf("%q is not in the vocabulary", p)
			}
			out = append(out, id)
		}
	}
	return append(out, t.end), nil
}

// split joins a word's bytes, always the pair that was learnt first.
func (t *Tokenizer) split(word string) []string {
	parts := make([]string, len(word))
	for i := range len(word) {
		parts[i] = t.bytes[word[i]]
	}
	parts[len(parts)-1] += t.suffix
	for len(parts) > 1 {
		best, at := math.MaxInt, -1
		for i := range len(parts) - 1 {
			if r, ok := t.ranks[[2]string{parts[i], parts[i+1]}]; ok && r < best {
				best, at = r, i
			}
		}
		if at < 0 {
			break
		}
		a, b := parts[at], parts[at+1]
		joined := parts[:0:0]
		for i := 0; i < len(parts); i++ {
			if i+1 < len(parts) && parts[i] == a && parts[i+1] == b {
				joined = append(joined, a+b)
				i++
				continue
			}
			joined = append(joined, parts[i])
		}
		parts = joined
	}
	return parts
}
