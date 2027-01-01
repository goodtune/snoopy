//go:build cgo && onnx

package activity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	ort "github.com/yalue/onnxruntime_go"
)

// Open loads the model in dir and ONNX Runtime from library. There can be
// one classifier at a time.
func Open(library, dir string, l Limits) (Classifier, Info, error) {
	m, err := LoadModel(dir)
	if err != nil {
		return nil, Info{}, err
	}
	// Look first: a missing file is the likely mistake, and dlopen's message
	// for it is not helpful.
	if _, err := os.Stat(library); err != nil {
		return nil, Info{}, err
	}
	// Official builds of ONNX Runtime from 1.29 on report usage to Microsoft
	// unless told otherwise before they start. The release we ship cannot,
	// but another library may be configured.
	if err := os.Setenv("ORT_DISABLE_TELEMETRY", "1"); err != nil {
		return nil, Info{}, err
	}
	ort.SetSharedLibraryPath(library)
	if err := ort.InitializeEnvironment(ort.WithLogLevelError()); err != nil {
		return nil, Info{}, err
	}
	e, err := newSession(filepath.Join(dir, m.Encoder), m)
	if err != nil {
		return nil, Info{}, errors.Join(err, ort.DestroyEnvironment())
	}
	return newClassifier(m, l, e), Info{Model: m.Name, Runtime: ort.GetVersion()}, nil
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
