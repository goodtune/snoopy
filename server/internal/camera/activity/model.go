package activity

import (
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
	"time"
)

// ManifestName is the file in a model directory that describes the model.
const ManifestName = "model.json"

// maxManifest bounds the manifest: 8 activities of a few thousand numbers.
const maxManifest = 4 << 20

// Interpolations that image encoders are trained with.
const (
	Bilinear = "bilinear"
	Bicubic  = "bicubic"
)

// What to do with a picture that is not square.
const (
	Center = "center"
	Squash = "squash"
)

// Model describes an image encoder, how it wants its pictures and what the
// activities look like to it. It is the content of model.json, which lies in
// one directory with the encoder.
type Model struct {
	Name       string `json:"name"`
	License    string `json:"license,omitempty"`
	Source     string `json:"source"`               // Fetched or Imported
	Repository string `json:"repository,omitempty"` // where it was fetched
	Revision   string `json:"revision,omitempty"`
	// Files are what the directory was made from.
	Files     []File    `json:"files,omitempty"`
	Generator string    `json:"generator,omitempty"` // the program that made it
	Created   time.Time `json:"created,omitzero"`

	Encoder string `json:"encoder"` // file name of the image encoder (ONNX)
	SHA256  string `json:"sha256"`  // its checksum
	Input   string `json:"input"`   // float32 [1, 3, Size, Size], RGB
	Output  string `json:"output"`  // float32 [1, n]

	// With the crop "center", a picture is resized until its shorter side is
	// Size, and its middle Size x Size is cut out. With "squash", all of it
	// is resized to Size x Size. Then every channel is scaled to
	// (v/255-Mean)/Std.
	Size          int        `json:"size"`
	Interpolation string     `json:"interpolation"`
	Crop          string     `json:"crop"`
	Mean          [3]float32 `json:"mean"`
	Std           [3]float32 `json:"std"`

	LogitScale float64 `json:"logit_scale"`
	// The limits that suit the model; without them, DefaultLimits apply.
	Threshold *float64 `json:"threshold,omitempty"`
	Margin    *float64 `json:"margin,omitempty"`

	// How the descriptions were turned into embeddings.
	PromptsSHA256 string                 `json:"prompts_sha256"` // PromptsSHA256()
	Text          TextInput              `json:"text"`
	Dimension     int                    `json:"embedding_dimension"`
	Embeddings    map[Activity][]float32 `json:"embeddings"` // unit length
}

// Where the camera looks for the model and the library that runs it.
//
// The model is not in the camera's own state directory, which the camera may
// write to: it is root's, and the camera only reads it.
const (
	DefaultDir     = "/var/lib/snoopy/activity"
	DefaultLibrary = "/usr/lib/snoopy/libonnxruntime.so"
)

// Where a model directory comes from.
const (
	Fetched  = "fetched"
	Imported = "imported"
)

// File is one that a model directory was made from.
type File struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// TextInput is what the text encoder was given.
type TextInput struct {
	Context   int   `json:"context_length"`
	Pad       int64 `json:"pad_id"`
	LowerCase bool  `json:"lower_case"`
}

// StaleError means that the embeddings are not those of this version's
// descriptions, so that results would be meaningless.
type StaleError struct{ Source string }

func (e *StaleError) Error() string {
	return "the model was prepared for another version of snoopy-camera"
}

// PromptsSHA256 identifies Activities and Prompts.
func PromptsSHA256() string {
	h := sha256.New()
	for _, a := range Activities {
		_, _ = fmt.Fprintf(h, "%q:%q\n", a, Prompts[a])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// limits returns when to believe the model.
func (m *Model) limits(o Overrides) Limits {
	l := DefaultLimits
	for _, from := range []Overrides{{m.Threshold, m.Margin}, o} {
		if from.Threshold != nil {
			l.Threshold = *from.Threshold
		}
		if from.Margin != nil {
			l.Margin = *from.Margin
		}
	}
	return l
}

func (m *Model) dim() int { return len(m.Embeddings[Activities[0]]) }

// LoadModel reads and checks dir's manifest and the encoder's checksum.
func LoadModel(dir string) (*Model, error) {
	f, err := os.Open(filepath.Join(dir, ManifestName)) //nolint:gosec // chosen by the administrator
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", ErrNoModel, err)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	m := new(Model)
	if err := json.NewDecoder(io.LimitReader(f, maxManifest)).Decode(m); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	sum, err := FileSHA256(filepath.Join(dir, m.Encoder))
	if err != nil {
		return nil, err
	}
	if sum != m.SHA256 {
		return nil, fmt.Errorf("%s is not the file that %s describes (SHA-256 %s)", filepath.Join(dir, m.Encoder), ManifestName, sum)
	}
	return m, nil
}

func (m *Model) validate() error {
	if m.PromptsSHA256 != PromptsSHA256() {
		return &StaleError{m.Source}
	}
	switch {
	case m.Name == "" || m.Input == "" || m.Output == "":
		return errors.New("name, input and output are required")
	case m.Encoder == "" || filepath.Base(m.Encoder) != m.Encoder || !filepath.IsLocal(m.Encoder):
		return errors.New("encoder must be the name of a file in the same directory")
	case m.Size < 32 || m.Size > 1024:
		return errors.New("size must be 32-1024")
	case m.Interpolation != Bilinear && m.Interpolation != Bicubic:
		return fmt.Errorf("interpolation must be %s or %s", Bilinear, Bicubic)
	case m.Crop != Center && m.Crop != Squash:
		return fmt.Errorf("crop must be %s or %s", Center, Squash)
	case !(m.LogitScale > 0 && m.LogitScale <= 1000):
		return errors.New("logit_scale must be above 0 and at most 1000")
	case len(m.Embeddings) != len(Activities) || m.Dimension != m.dim():
		return fmt.Errorf("embeddings of exactly %v with embedding_dimension numbers are required", Activities)
	}
	for _, l := range []*float64{m.Threshold, m.Margin} {
		if l != nil && !(*l >= 0 && *l <= 1) {
			return errors.New("threshold and margin must be 0-1")
		}
	}
	for _, v := range m.Mean {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return errors.New("mean must be finite")
		}
	}
	for _, v := range m.Std {
		if !(v > 0) {
			return errors.New("std must be above 0")
		}
	}
	for _, a := range Activities {
		e := m.Embeddings[a]
		if len(e) == 0 || len(e) != m.dim() {
			return fmt.Errorf("the embedding of %s is missing or has another length", a)
		}
		var n float64
		for _, v := range e {
			n += float64(v) * float64(v)
		}
		if !(math.Abs(n-1) < 1e-3) {
			return fmt.Errorf("the embedding of %s does not have unit length", a)
		}
	}
	return nil
}

// FileSHA256 returns the checksum of a file, in hexadecimal.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // chosen by the administrator
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Average returns the mean direction of vectors, with unit length.
func Average(vectors [][]float32) ([]float32, error) {
	if len(vectors) == 0 {
		return nil, errors.New("nothing to average")
	}
	sum := make([]float64, len(vectors[0]))
	for _, v := range vectors {
		if len(v) != len(sum) {
			return nil, errors.New("vectors of different lengths")
		}
		n := length(v)
		if !(n > 0) {
			return nil, errors.New("vector without a direction")
		}
		for i := range v {
			sum[i] += float64(v[i]) / n
		}
	}
	out := make([]float32, len(sum))
	for i := range sum {
		out[i] = float32(sum[i])
	}
	n := length(out)
	if !(n > 0) {
		return nil, errors.New("vectors cancel out")
	}
	for i := range out {
		out[i] = float32(float64(out[i]) / n)
	}
	return slices.Clip(out), nil
}

func length(v []float32) float64 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	return math.Sqrt(n)
}
