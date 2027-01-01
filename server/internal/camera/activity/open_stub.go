//go:build !(cgo && onnx)

package activity

// Open returns ErrNotBuilt: this is a build without ONNX Runtime.
func Open(_, _ string, _ Overrides) (Classifier, Info, error) { return nil, Info{}, ErrNotBuilt }

// RuntimeVersion returns ErrNotBuilt.
func RuntimeVersion(string) (string, error) { return "", ErrNotBuilt }

// EmbedText returns ErrNotBuilt.
func EmbedText(_, _, _, _, _ string, _ bool, _, _ [][]int64) ([][]float32, error) {
	return nil, ErrNotBuilt
}
