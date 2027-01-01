// Package modeldir makes the directory with the model of the activity
// classification (activity.Model), from the files that CLIP-family models are
// published as. Import takes files that are there; Fetch gets those of the
// supported model first, and is otherwise the same. Only Fetch uses the
// network, and the camera itself uses neither.
package modeldir

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/bpe"
	"snoopy/internal/camera/activity/onnxfile"
)

// Names in a model directory, besides activity.ManifestName.
const (
	encoderName = "image_encoder.onnx"
	licenseName = "LICENSE"
)

// maxFile bounds what is read into memory. Protocol buffers, and so ONNX
// files, cannot be larger than 2 GiB.
const maxFile = 2 << 30

// Engine runs models.
type Engine interface {
	// Version says which ONNX Runtime there is, or why there is none.
	Version() (string, error)
	// EmbedText is activity.EmbedText.
	EmbedText(model, ids, mask, output string, narrow bool, rows, masks [][]int64) ([][]float32, error)
	// Try loads a model directory and classifies one picture with it.
	Try(dir string) error
}

// Library is the Engine in an ONNX Runtime library.
type Library string

// Version implements Engine.
func (l Library) Version() (string, error) { return activity.RuntimeVersion(string(l)) }

// EmbedText implements Engine.
func (l Library) EmbedText(model, ids, mask, output string, narrow bool, rows, masks [][]int64) ([][]float32, error) {
	return activity.EmbedText(string(l), model, ids, mask, output, narrow, rows, masks)
}

// Try implements Engine.
func (l Library) Try(dir string) (err error) {
	c, _, err := activity.Open(string(l), dir, activity.Overrides{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	f, err := activity.FrameOf(testPicture())
	if err != nil {
		return err
	}
	r, err := c.Classify(context.Background(), f)
	if err == nil && r.Score == 0 {
		return errors.New("the image encoder does not return usable numbers")
	}
	return err
}

// Spec is what Import makes a model directory from.
type Spec struct {
	Name, License        string
	Source               string // activity.Fetched or Imported
	Repository, Revision string
	LicenseText          []byte // becomes the file LICENSE, if any
	Generator            string

	// The encoders (ONNX), which may be one and the same file.
	Vision, Text string
	// Tokenizer is a tokenizer.json, or a directory with vocab.json and
	// merges.txt.
	Tokenizer string
	// Want has the checksums that files have to have, by path.
	Want map[string]string

	// Names of inputs and outputs; those left empty are found out.
	VisionInput, VisionOutput, TextInput, TextOutput string

	// Preprocessor is a preprocessor_config.json, or empty. What is set
	// below takes precedence.
	Preprocessor  string
	Size          int
	Interpolation string
	Crop          string
	Mean, Std     *[3]float32

	LogitScale        float64
	Context           int // 0: what the encoder wants, or 77
	Pad               int64
	Threshold, Margin *float64
}

// source is a file that was read and checked.
type source struct {
	data []byte
	file activity.File
}

func (s *Spec) read(path string) (source, error) {
	f, err := os.Open(path) //nolint:gosec // named on the command line
	if err != nil {
		return source{}, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	switch {
	case err != nil:
		return source{}, err
	case !st.Mode().IsRegular():
		return source{}, fmt.Errorf("%s is not a file", path)
	case st.Size() > maxFile:
		return source{}, fmt.Errorf("%s is too large", path)
	}
	b := make([]byte, st.Size())
	if _, err := io.ReadFull(f, b); err != nil {
		return source{}, fmt.Errorf("%s: %w", path, err)
	}
	sum := sha256.Sum256(b)
	out := source{b, activity.File{Name: filepath.Base(path), SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b))}}
	if want, ok := s.Want[path]; ok && want != out.file.SHA256 {
		return source{}, &ChecksumError{Name: filepath.Base(path), Want: want, Got: out.file.SHA256}
	}
	return out, nil
}

// ChecksumError means that a file is not the one that it should be.
type ChecksumError struct{ Name, Want, Got string }

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("%s is not the expected file: its SHA-256 is %s, not %s", e.Name, e.Got, e.Want)
}

// Import makes the model directory dir. It replaces one that is there only
// when everything worked, in one step. Progress goes to say.
func Import(ctx context.Context, e Engine, dir string, s Spec, say func(format string, args ...any)) error {
	st, err := newStaging(dir)
	if err != nil {
		return err
	}
	defer st.remove()
	if err := build(ctx, e, st, s, say); err != nil {
		return err
	}
	return st.install()
}

func build(ctx context.Context, e Engine, st *staging, s Spec, say func(string, ...any)) error {
	m := &activity.Model{
		Name: s.Name, License: s.License, Source: s.Source, Repository: s.Repository, Revision: s.Revision,
		Generator: s.Generator, Created: time.Now().UTC().Truncate(time.Second),
		Encoder: encoderName, LogitScale: s.LogitScale, Threshold: s.Threshold, Margin: s.Margin,
		PromptsSHA256: activity.PromptsSHA256(),
	}
	t := &textEncoder{file: filepath.Join(st.work, "text_encoder.onnx")}
	if err := encoders(s, st, m, t); err != nil {
		return err
	}
	if err := preprocessing(s, m); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	say("working out what the activities look like to the model")
	if err := embeddings(e, s, m, t, say); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(st.model, activity.ManifestName), append(b, '\n')); err != nil {
		return err
	}
	if s.LicenseText != nil {
		if err := writeFile(filepath.Join(st.model, licenseName), s.LicenseText); err != nil {
			return err
		}
	}
	say("trying the model")
	if err := e.Try(st.model); err != nil {
		return fmt.Errorf("the model does not work: %w", err)
	}
	return nil
}

// textEncoder is how to run a text encoder.
type textEncoder struct {
	file              string
	ids, mask, output string
	narrow            bool // 32-bit inputs
	context           int  // or 0, if it takes any length
}

// encoders writes the two encoders and finds out how to use them. Only the
// image encoder's input and output go into the manifest.
func encoders(s Spec, st *staging, m *activity.Model, t *textEncoder) error {
	src, err := s.read(s.Vision)
	if err != nil {
		return err
	}
	m.Files = append(m.Files, src.file)
	f, err := parse(s.Vision, src.data)
	if err != nil {
		return err
	}
	in, err := pick(s.Vision, "input", "--vision-input", s.VisionInput, f.Inputs, []string{"pixel_values"}, func(v onnxfile.Value) bool { return len(v.Dims) == 4 })
	if err != nil {
		return err
	}
	out, err := pick(s.Vision, "output", "--vision-output", s.VisionOutput, f.Outputs, []string{"image_embeds", "image_features", "image_embeddings"}, isVector)
	if err != nil {
		return err
	}
	if in.Elem != onnxfile.Float32 || out.Elem != onnxfile.Float32 {
		return fmt.Errorf("%s: the image encoder's input %s and output %s have to be 32-bit float (FP32)", s.Vision, in.Name, out.Name)
	}
	if len(in.Dims) != 4 || !one(in.Dims[0]) || in.Dims[1] != 3 && in.Dims[1] != onnxfile.Dynamic || in.Dims[2] != in.Dims[3] {
		return fmt.Errorf("%s: the image encoder's input %s has the shape %v, not [1, 3, size, size]", s.Vision, in.Name, in.Dims)
	}
	m.Input, m.Output = in.Name, out.Name
	if n := in.Dims[2]; n != onnxfile.Dynamic {
		m.Size = int(n)
	}
	dst := filepath.Join(st.model, m.Encoder)
	if err := writeEncoder(dst, f, src.data, []string{in.Name}, out.Name); err != nil {
		return fmt.Errorf("%s: %w", s.Vision, err)
	}
	if m.SHA256, err = activity.FileSHA256(dst); err != nil {
		return err
	}

	if s.Text != s.Vision {
		if src, err = s.read(s.Text); err != nil {
			return err
		}
		m.Files = append(m.Files, src.file)
		if f, err = parse(s.Text, src.data); err != nil {
			return err
		}
	}
	isMask := func(v onnxfile.Value) bool { return v.Name == "attention_mask" }
	in, err = pick(s.Text, "input", "--text-input", s.TextInput, f.Inputs, []string{"input_ids"}, func(v onnxfile.Value) bool {
		return len(v.Dims) == 2 && !isMask(v) && (v.Elem == onnxfile.Int64 || v.Elem == onnxfile.Int32)
	})
	if err != nil {
		return err
	}
	out, err = pick(s.Text, "output", "--text-output", s.TextOutput, f.Outputs, []string{"text_embeds", "text_features", "text_embeddings"}, isVector)
	if err != nil {
		return err
	}
	if out.Elem != onnxfile.Float32 || in.Elem != onnxfile.Int64 && in.Elem != onnxfile.Int32 {
		return fmt.Errorf("%s: the text encoder's input %s has to be integers and its output %s 32-bit float (FP32)", s.Text, in.Name, out.Name)
	}
	if len(in.Dims) != 2 || !one(in.Dims[0]) {
		return fmt.Errorf("%s: the text encoder's input %s has the shape %v, not [1, length]", s.Text, in.Name, in.Dims)
	}
	if n := in.Dims[1]; n != onnxfile.Dynamic {
		t.context = int(n)
	}
	t.ids, t.output, t.narrow = in.Name, out.Name, in.Elem == onnxfile.Int32
	inputs := []string{in.Name}
	if i := slices.IndexFunc(f.Inputs, isMask); i >= 0 {
		if f.Inputs[i].Elem != in.Elem {
			return fmt.Errorf("%s: %s and attention_mask have different types", s.Text, in.Name)
		}
		t.mask = "attention_mask"
		inputs = append(inputs, t.mask)
	}
	if err := writeEncoder(t.file, f, src.data, inputs, out.Name); err != nil {
		return fmt.Errorf("%s: %w", s.Text, err)
	}
	return nil
}

func parse(path string, b []byte) (*onnxfile.Model, error) {
	f, err := onnxfile.Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.External {
		return nil, fmt.Errorf("%s keeps its weights in another file, which is not supported; use an export in one file", path)
	}
	return f, nil
}

func one(n int64) bool { return n == 1 || n == onnxfile.Dynamic }

func isVector(v onnxfile.Value) bool { return len(v.Dims) == 2 }

// pick chooses an input or output: the one that was asked for, else one with
// a name that is usual, else the only one that looks right.
func pick(path, kind, flag, asked string, from []onnxfile.Value, usual []string, fits func(onnxfile.Value) bool) (onnxfile.Value, error) {
	var names []string
	for _, v := range from {
		names = append(names, v.Name)
	}
	list := strings.Join(names, ", ")
	if asked != "" {
		if i := slices.Index(names, asked); i >= 0 {
			return from[i], nil
		}
		return onnxfile.Value{}, fmt.Errorf("%s has no %s %q (%s), only: %s", path, kind, asked, flag, list)
	}
	for _, u := range usual {
		if i := slices.Index(names, u); i >= 0 {
			return from[i], nil
		}
	}
	first := slices.IndexFunc(from, fits)
	if first < 0 || slices.ContainsFunc(from[first+1:], fits) {
		return onnxfile.Value{}, fmt.Errorf("%s: cannot tell which %s to use; name it with %s. There are: %s", path, kind, flag, list)
	}
	return from[first], nil
}

// writeEncoder copies a file, or cuts the encoder out of it if there is
// something else in it.
func writeEncoder(dst string, f *onnxfile.Model, data []byte, inputs []string, output string) error {
	if len(f.Inputs) == len(inputs) && len(f.Outputs) == 1 {
		return writeFile(dst, data)
	}
	return create(dst, func(w io.Writer) error { return f.Extract(w, inputs, []string{output}) })
}

// embeddings fills in what the activities' descriptions mean to the model.
func embeddings(e Engine, s Spec, m *activity.Model, t *textEncoder, say func(string, ...any)) error {
	tok, files, err := s.tokenizer()
	if err != nil {
		return err
	}
	m.Files = append(m.Files, files...)
	in := activity.TextInput{Context: s.Context, Pad: s.Pad, LowerCase: tok.LowerCase}
	switch {
	case in.Context == 0 && t.context == 0:
		in.Context = 77
	case in.Context == 0:
		in.Context = t.context
	case t.context != 0 && t.context != in.Context:
		return fmt.Errorf("the text encoder takes %d tokens, not %d", t.context, in.Context)
	}
	m.Text = in
	var rows, masks [][]int64
	for _, a := range activity.Activities {
		for _, p := range activity.Prompts[a] {
			row, mask, err := pad(tok, p, in)
			if err != nil {
				return err
			}
			rows, masks = append(rows, row), append(masks, mask)
		}
	}
	// One more with other padding, to see whether the encoder cares.
	other := slices.Clone(rows[0])
	end := other[sumOf(masks[0])-1]
	if end == in.Pad {
		end = 0
	}
	for i := int(sumOf(masks[0])); i < len(other); i++ {
		other[i] = end
	}
	all, err := e.EmbedText(t.file, t.ids, t.mask, t.output, t.narrow, append(rows, other), append(masks, masks[0]))
	if err != nil {
		return fmt.Errorf("text encoder: %w", err)
	}
	if len(all) != len(rows)+1 {
		return errors.New("text encoder: unexpected number of results")
	}
	same, err := cosine(all[0], all[len(rows)])
	if err != nil {
		return fmt.Errorf("text encoder: %w", err)
	}
	if same < 0.999 {
		say("note: this text encoder also reads the padding after a text. It is filled with token %d; if the model was trained with another, give that as --pad-id, or the results will be wrong", in.Pad)
	}
	m.Embeddings = map[activity.Activity][]float32{}
	for _, a := range activity.Activities {
		n := len(activity.Prompts[a])
		if m.Embeddings[a], err = activity.Average(all[:n]); err != nil {
			return fmt.Errorf("%s: %w", a, err)
		}
		all = all[n:]
		if m.Dimension = len(m.Embeddings[a]); m.Dimension != len(m.Embeddings[activity.Activities[0]]) {
			return errors.New("text encoder: results of different lengths")
		}
	}
	first := activity.Activities[0]
	for _, a := range activity.Activities[1:] {
		if same, err := cosine(m.Embeddings[first], m.Embeddings[a]); err != nil || same > 0.9999 {
			return errors.New("every text means the same to the text encoder: the tokenizer, or the text encoder's input or output, is the wrong one")
		}
	}
	return nil
}

func sumOf(v []int64) (n int64) {
	for _, x := range v {
		n += x
	}
	return n
}

func pad(tok *bpe.Tokenizer, text string, in activity.TextInput) (row, mask []int64, err error) {
	ids, err := tok.Encode(text)
	if err != nil {
		return nil, nil, fmt.Errorf("tokenizer: %q: %w", text, err)
	}
	if len(ids) > in.Context {
		return nil, nil, fmt.Errorf("%q is longer than %d tokens", text, in.Context)
	}
	row, mask = make([]int64, in.Context), make([]int64, in.Context)
	for i := range row {
		row[i] = in.Pad
		if i < len(ids) {
			row[i], mask[i] = ids[i], 1
		}
	}
	return row, mask, nil
}

func cosine(a, b []float32) (float64, error) {
	if len(a) != len(b) {
		return 0, errors.New("results of different lengths")
	}
	var ab, aa, bb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
	}
	c := ab / math.Sqrt(aa*bb)
	if math.IsNaN(c) {
		return 0, errors.New("no usable numbers")
	}
	return c, nil
}

func (s *Spec) tokenizer() (*bpe.Tokenizer, []activity.File, error) {
	st, err := os.Stat(s.Tokenizer)
	if err != nil {
		return nil, nil, err
	}
	if !st.IsDir() {
		src, err := s.read(s.Tokenizer)
		if err != nil {
			return nil, nil, err
		}
		t, err := bpe.FromJSON(strings.NewReader(string(src.data)))
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", s.Tokenizer, err)
		}
		return t, []activity.File{src.file}, nil
	}
	vocab, err := s.read(filepath.Join(s.Tokenizer, "vocab.json"))
	if err != nil {
		return nil, nil, err
	}
	merges, err := s.read(filepath.Join(s.Tokenizer, "merges.txt"))
	if err != nil {
		return nil, nil, err
	}
	t, err := bpe.New(strings.NewReader(string(vocab.data)), strings.NewReader(string(merges.data)))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", s.Tokenizer, err)
	}
	return t, []activity.File{vocab.file, merges.file}, nil
}
