// Package activitytest makes small CLIP-like models for tests, whose
// arithmetic can be checked by hand, with a tokenizer, and runs them without
// ONNX Runtime.
package activitytest

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
)

// Field encodes a protocol buffer field: a number, or a string, bytes or
// message.
func Field(field int, v any) []byte {
	switch v := v.(type) {
	case int:
		return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3), uint64(v)) //nolint:gosec // small
	case string:
		return Field(field, []byte(v))
	case []byte:
		return append(binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3|2), uint64(len(v))), v...) //nolint:gosec // small
	}
	panic("unsupported")
}

// Node is a node of a graph.
func Node(op string, in, out []string, attributes ...[]byte) []byte {
	var b []byte
	for _, s := range in {
		b = append(b, Field(1, s)...)
	}
	for _, s := range out {
		b = append(b, Field(2, s)...)
	}
	b = append(b, Field(4, op)...)
	for _, a := range attributes {
		b = append(b, Field(5, a)...)
	}
	return Field(1, b)
}

// Int is an attribute with a number, and Ints one with a list.
func Int(name string, v int) []byte {
	return slices.Concat(Field(1, name), Field(3, v), Field(20, 2))
}

// Ints is an attribute with a list of numbers.
func Ints(name string, v ...int) []byte {
	b := Field(1, name)
	for _, n := range v {
		b = append(b, Field(8, n)...)
	}
	return append(b, Field(20, 7)...)
}

// Input and Output declare a value; a dimension of 0 is dynamic.
func Input(name string, elem int, dims ...int) []byte { return value(11, name, elem, dims) }

// Output declares an output.
func Output(name string, elem int, dims ...int) []byte { return value(12, name, elem, dims) }

func value(field int, name string, elem int, dims []int) []byte {
	var shape []byte
	for _, d := range dims {
		dim := Field(2, "any")
		if d > 0 {
			dim = Field(1, d)
		}
		shape = append(shape, Field(1, dim)...)
	}
	return Field(field, slices.Concat(Field(1, name), Field(2, Field(1, slices.Concat(Field(1, elem), Field(2, shape))))))
}

// Weights is an initializer of 32-bit floats.
func Weights(name string, v []float32, dims ...int) []byte {
	var b, raw []byte
	for _, d := range dims {
		b = append(b, Field(1, d)...)
	}
	for _, x := range v {
		raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(x))
	}
	return Field(5, slices.Concat(b, Field(2, 1), Field(8, name), Field(9, raw)))
}

// Model is a file with a graph of these parts.
func Model(parts ...[]byte) []byte {
	return slices.Concat(Field(1, 7), Field(7, append(slices.Concat(parts...), Field(2, "test")...)), Field(8, Field(2, 12)))
}

// Names are those of a model's inputs and outputs. Without a Mask, the text
// encoder also reads the padding.
type Names struct{ Pixels, Image, Tokens, Mask, Text string }

// Usual are the names in Hugging Face's exports.
var Usual = Names{"pixel_values", "image_embeds", "input_ids", "attention_mask", "text_embeds"}

// Vision returns the parts of an image encoder: the average of each channel
// of a size x size picture.
func Vision(n Names, size int) []byte {
	return slices.Concat(
		Node("GlobalAveragePool", []string{n.Pixels}, []string{"v/pooled"}),
		Node("Flatten", []string{"v/pooled"}, []string{"v/flat"}),
		Node("MatMul", []string{"v/flat", "v/weight"}, []string{n.Image}),
		Weights("v/weight", []float32{1, 0, 0, 0, 1, 0, 0, 0, 1}, 3, 3),
		Input(n.Pixels, 1, 0, 3, size, size), Output(n.Image, 1, 0, 3))
}

// vector is what a token means: the same in the graph and in Engine.
func vector(id int) [3]float32 {
	x := float64(id)
	return [3]float32{float32(math.Sin(x)), float32(math.Sin(2*x + 1)), float32(math.Cos(3 * x))}
}

// Text returns the parts of a text encoder for context tokens: the sum of
// the tokens' vectors.
func Text(n Names, context int) []byte {
	var table []float32
	for id := range vocabulary {
		v := vector(id)
		table = append(table, v[:]...)
	}
	b := slices.Concat(
		Weights("t/table", table, vocabulary, 3),
		Node("Gather", []string{"t/table", n.Tokens}, []string{"t/looked"}))
	last := "t/looked"
	if n.Mask != "" {
		b = slices.Concat(b,
			Node("Cast", []string{n.Mask}, []string{"t/cast"}, Int("to", 1)),
			Node("Unsqueeze", []string{"t/cast"}, []string{"t/mask"}, Ints("axes", 2)),
			Node("Mul", []string{last, "t/mask"}, []string{"t/masked"}),
			Input(n.Mask, 7, 0, context))
		last = "t/masked"
	}
	return slices.Concat(b,
		Node("ReduceSum", []string{last}, []string{n.Text}, Ints("axes", 1), Int("keepdims", 0)),
		Input(n.Tokens, 7, 0, context), Output(n.Text, 1, 0, 3))
}

// Start and End are the tokenizer's tokens around a text. Every printable
// ASCII character is a token with its own number, and at the end of a word
// with 128 more.
const (
	Start      = 256
	End        = 257
	vocabulary = 258
)

// Tokenizer is a tokenizer.json. With strings, its merges, of which it has
// one that no English text needs, are written as they were in older files.
func Tokenizer(strings bool) []byte {
	vocab := map[string]int{"<s>": Start, "</s>": End}
	for c := '!'; c <= '~'; c++ {
		vocab[string(c)], vocab[string(c)+"</w>"] = int(c), int(c)+128
	}
	type m = map[string]any
	merges := []any{[]string{"~", "~"}}
	post := m{"type": "RobertaProcessing", "cls": []any{"<s>", Start}, "sep": []any{"</s>", End}}
	if strings {
		merges = []any{"~ ~"}
		token := func(s string) m { return m{"SpecialToken": m{"id": s, "type_id": 0}} }
		post = m{"type": "TemplateProcessing", "single": []any{token("<s>"), m{"Sequence": m{"id": "A", "type_id": 0}}, token("</s>")}}
	}
	b, err := json.Marshal(m{
		"normalizer": m{"type": "Sequence", "normalizers": []m{{"type": "NFC"}, {"type": "Lowercase"}}},
		"pre_tokenizer": m{"type": "Sequence", "pretokenizers": []m{
			{"type": "Split", "pattern": m{"Regex": `[\p{L}]+|[\p{N}]|[^\s\p{L}\p{N}]+`}, "behavior": "Removed", "invert": true},
			{"type": "ByteLevel", "add_prefix_space": false}}},
		"post_processor": post,
		"model":          m{"type": "BPE", "end_of_word_suffix": "</w>", "continuing_subword_prefix": "", "vocab": vocab, "merges": merges},
	})
	if err != nil {
		panic(err)
	}
	return b
}

// Engine computes what the models here do, without ONNX Runtime.
type Engine struct {
	Missing error        // what Version returns
	Fail    error        // what Try returns
	Runs    int          // of EmbedText
	OnEmbed func(string) // sees the text encoder's file, if set
}

// Version implements modeldir.Engine.
func (e *Engine) Version() (string, error) { return "test", e.Missing }

// EmbedText implements modeldir.Engine.
func (e *Engine) EmbedText(model, _, mask, _ string, _ bool, rows, masks [][]int64) ([][]float32, error) {
	e.Runs++
	if e.OnEmbed != nil {
		e.OnEmbed(model)
	}
	out := make([][]float32, len(rows))
	for i, row := range rows {
		var sum [3]float32
		for j, id := range row {
			if id < 0 || id >= vocabulary {
				return nil, errors.New("token out of range")
			}
			if mask == "" || masks[i][j] == 1 {
				v := vector(int(id))
				for k := range sum {
					sum[k] += v[k]
				}
			}
		}
		out[i] = sum[:]
	}
	return out, nil
}

// Try implements modeldir.Engine.
func (e *Engine) Try(dir string) error {
	_, err := os.Stat(filepath.Join(dir, "model.json"))
	return errors.Join(err, e.Fail)
}
