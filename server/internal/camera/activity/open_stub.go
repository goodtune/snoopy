//go:build !(cgo && onnx)

package activity

// Open returns ErrNotBuilt: this is a build without ONNX Runtime.
func Open(_, _ string, _ Limits) (Classifier, Info, error) { return nil, Info{}, ErrNotBuilt }
