//go:build cgo && onnx

package activity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	ort "github.com/yalue/onnxruntime_go"
)

// Open loads the model in dir and ONNX Runtime from library. There can be
// one classifier at a time.
func Open(library, dir string, o Overrides) (Classifier, Info, error) {
	m, err := LoadModel(dir)
	if err != nil {
		return nil, Info{}, err
	}
	if err := start(library); err != nil {
		return nil, Info{}, err
	}
	e, err := newSession(filepath.Join(dir, m.Encoder), m)
	if err != nil {
		return nil, Info{}, errors.Join(err, ort.DestroyEnvironment())
	}
	l := m.limits(o)
	return newClassifier(m, l, e), Info{Model: m.Name, Limits: l, Runtime: ort.GetVersion()}, nil
}

// start loads ONNX Runtime.
func start(library string) error {
	// Look first: a missing file is the likely mistake, and dlopen's message
	// for it is not helpful.
	if _, err := os.Stat(library); err != nil {
		return err
	}
	// Official builds of ONNX Runtime from 1.29 on report usage to Microsoft
	// unless told otherwise before they start. The release we ship cannot,
	// but another library may be configured.
	if err := os.Setenv("ORT_DISABLE_TELEMETRY", "1"); err != nil {
		return err
	}
	ort.SetSharedLibraryPath(library)
	return ort.InitializeEnvironment(ort.WithLogLevelError())
}

// RuntimeVersion loads ONNX Runtime from library to see if it works.
func RuntimeVersion(library string) (string, error) {
	if err := start(library); err != nil {
		return "", err
	}
	v := ort.GetVersion()
	return v, ort.DestroyEnvironment()
}

// EmbedText runs a text encoder (an ONNX file) once for each row of tokens,
// all of which have the same length. Masks say which of them are text; they
// are used if mask, the name of that input, is not empty. The inputs are
// 64-bit integers, or 32-bit if narrow.
func EmbedText(library, model, ids, mask, output string, narrow bool, rows, masks [][]int64) (_ [][]float32, err error) {
	if err := start(library); err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, ort.DestroyEnvironment()) }()
	names := []string{ids}
	if mask != "" {
		names = append(names, mask)
	}
	s, err := ort.NewDynamicAdvancedSession(model, names, []string{output}, nil)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, s.Destroy()) }()
	out := make([][]float32, len(rows))
	for i := range rows {
		if out[i], err = embed(s, narrow, [][]int64{rows[i], masks[i]}[:len(names)]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func embed(s *ort.DynamicAdvancedSession, narrow bool, inputs [][]int64) (_ []float32, err error) {
	var values []ort.Value
	defer func() {
		for _, v := range values {
			err = errors.Join(err, v.Destroy())
		}
	}()
	for _, in := range inputs {
		v, err := integers(narrow, in)
		if err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	result := []ort.Value{nil}
	if err := s.Run(values, result); err != nil {
		return nil, err
	}
	values = append(values, result[0])
	t, ok := result[0].(*ort.Tensor[float32])
	if !ok {
		return nil, errors.New("the text encoder's output is not 32-bit float")
	}
	return slices.Clone(t.GetData()), nil
}

func integers(narrow bool, in []int64) (ort.Value, error) {
	shape := ort.NewShape(1, int64(len(in)))
	if !narrow {
		return ort.NewTensor(shape, in)
	}
	short := make([]int32, len(in))
	for i, v := range in {
		short[i] = int32(v) //nolint:gosec // token numbers are small
	}
	return ort.NewTensor(shape, short)
}

// session is a loaded image encoder with its input and output.
type session struct {
	in, out *ort.Tensor[float32]
	s       *ort.AdvancedSession
}

func newSession(path string, m *Model) (_ *session, err error) {
	e := &session{}
	defer func() {
		if err != nil {
			err = errors.Join(err, e.destroy())
		}
	}()
	size := int64(m.Size)
	if e.in, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, size, size)); err != nil {
		return nil, err
	}
	if e.out, err = ort.NewEmptyTensor[float32](ort.NewShape(1, int64(m.dim()))); err != nil {
		return nil, err
	}
	o, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer func() { _ = o.Destroy() }()
	// One thread, the calling one, which never waits in a busy loop.
	if err = errors.Join(
		o.SetIntraOpNumThreads(1),
		o.SetInterOpNumThreads(1),
		o.SetExecutionMode(ort.ExecutionModeSequential),
		o.AddSessionConfigEntry("session.intra_op.allow_spinning", "0"),
		o.AddSessionConfigEntry("session.inter_op.allow_spinning", "0"),
		o.SetGraphOptimizationLevel(ort.GraphOptimizationLevelEnableAll),
	); err != nil {
		return nil, err
	}
	e.s, err = ort.NewAdvancedSession(path, []string{m.Input}, []string{m.Output}, []ort.Value{e.in}, []ort.Value{e.out}, o)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return e, nil
}

func (e *session) input() []float32 { return e.in.GetData() }

func (e *session) run() ([]float32, error) {
	if err := e.s.Run(); err != nil {
		return nil, err
	}
	return e.out.GetData(), nil
}

func (e *session) close() error { return errors.Join(e.destroy(), ort.DestroyEnvironment()) }

func (e *session) destroy() error {
	var errs []error
	if e.s != nil {
		errs = append(errs, e.s.Destroy())
	}
	if e.in != nil {
		errs = append(errs, e.in.Destroy())
	}
	if e.out != nil {
		errs = append(errs, e.out.Destroy())
	}
	return errors.Join(errs...)
}
