// Package bpe is the tokenizer of CLIP's text encoders (byte pair encoding
// over lower-cased text). Only the generator of the activities' embeddings
// needs it; the camera does not.
package bpe

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
)

// Context is the length of a CLIP text encoder's input.
const Context = 77

const (
	startToken = "<|startoftext|>"
	endToken   = "<|endoftext|>"
	wordEnd    = "</w>"
)

var words = regexp.MustCompile(`'s|'t|'re|'ve|'m|'ll|'d|\p{L}+|\p{N}|[^\s\p{L}\p{N}]+`)

// Tokenizer holds a vocabulary.
type Tokenizer struct {
	ids   map[string]int64
	ranks map[[2]string]int
	bytes [256]string
}

// New reads vocab.json and merges.txt as published with CLIP models.
func New(vocab, merges io.Reader) (*Tokenizer, error) {
	t := &Tokenizer{ranks: map[[2]string]int{}, bytes: byteRunes()}
	if err := json.NewDecoder(vocab).Decode(&t.ids); err != nil {
		return nil, fmt.Errorf("vocabulary: %w", err)
	}
	for _, s := range []string{startToken, endToken} {
		if _, ok := t.ids[s]; !ok {
			return nil, fmt.Errorf("vocabulary without %s", s)
		}
	}
	sc := bufio.NewScanner(merges)
	for sc.Scan() {
		a, b, ok := strings.Cut(sc.Text(), " ")
		if !ok || strings.HasPrefix(sc.Text(), "#version") {
			continue
		}
		t.ranks[[2]string{a, b}] = len(t.ranks)
	}
	return t, sc.Err()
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
	out := []int64{t.ids[startToken]}
	for _, w := range words.FindAllString(strings.ToLower(text), -1) {
		for _, p := range t.split(w) {
			id, ok := t.ids[p]
			if !ok {
				return nil, fmt.Errorf("%q is not in the vocabulary", p)
			}
			out = append(out, id)
		}
	}
	if out = append(out, t.ids[endToken]); len(out) > Context {
		return nil, fmt.Errorf("%q is longer than %d tokens", text, Context)
	}
	return out, nil
}

// split joins a word's bytes, always the pair that was learnt first.
func (t *Tokenizer) split(word string) []string {
	parts := make([]string, len(word))
	for i := range len(word) {
		parts[i] = t.bytes[word[i]]
	}
	parts[len(parts)-1] += wordEnd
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
