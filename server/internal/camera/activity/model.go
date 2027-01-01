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

// Model describes an image encoder, how it wants its pictures and what the
// activities look like to it. It is the content of model.json, which lies in
// one directory with the encoder.
type Model struct {
	Name    string `json:"name"`
	License string `json:"license"`
	Source  string `json:"source,omitempty"`

	Encoder string `json:"encoder"` // file name of the image encoder (ONNX)
	SHA256  string `json:"sha256"`  // its checksum
	Input   string `json:"input"`   // float32 [1, 3, Size, Size], RGB
	Output  string `json:"output"`  // float32 [1, n]

	// A picture is resized until its shorter side is Size, its middle
	// Size x Size is cut out, and every channel scaled to (v/255-Mean)/Std.
	Size          int        `json:"size"`
	Interpolation string     `json:"interpolation"`
	Mean          [3]float32 `json:"mean"`
	Std           [3]float32 `json:"std"`

	LogitScale float64                `json:"logit_scale"`
	Embeddings map[Activity][]float32 `json:"embeddings"` // unit length
}

func (m *Model) dim() int { return len(m.Embeddings[Activities[0]]) }

// LoadModel reads and checks dir's manifest and the encoder's checksum.
func LoadModel(dir string) (*Model, error) {
	f, err := os.Open(filepath.Join(dir, ManifestName)) //nolint:gosec // chosen by the administrator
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
	switch {
	case m.Name == "" || m.Input == "" || m.Output == "":
		return errors.New("name, input and output are required")
	case m.Encoder == "" || filepath.Base(m.Encoder) != m.Encoder || !filepath.IsLocal(m.Encoder):
		return errors.New("encoder must be the name of a file in the same directory")
	case m.Size < 32 || m.Size > 1024:
		return errors.New("size must be 32-1024")
	case m.Interpolation != Bilinear && m.Interpolation != Bicubic:
		return fmt.Errorf("interpolation must be %s or %s", Bilinear, Bicubic)
	case !(m.LogitScale > 0 && m.LogitScale <= 1000):
		return errors.New("logit_scale must be above 0 and at most 1000")
	case len(m.Embeddings) != len(Activities):
		return fmt.Errorf("embeddings of exactly %v are required; generate them again", Activities)
	}
	for _, v := range m.Std {
		if !(v > 0) {
			return errors.New("std must be above 0")
		}
	}
	for _, a := range Activities {
		e := m.Embeddings[a]
		if len(e) == 0 || len(e) != m.dim() {
			return fmt.Errorf("the embedding of %s is missing or has another length; generate them again", a)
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
