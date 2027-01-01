//go:build cgo && onnx

// Command gen-embeddings makes a model directory for snoopy-camera: the
// image encoder of a CLIP-family model, and model.json with how it wants its
// pictures and the embeddings of the activities' descriptions
// (activity.Prompts). It is a tool for whoever provides the model; the camera
// needs neither it nor the text encoder.
//
//	go run -tags onnx ./internal/camera/activity/cmd/gen-embeddings \
//	  -library /usr/lib/snoopy/libonnxruntime.so \
//	  -image vision_model.onnx -text text_model.onnx \
//	  -preprocessor preprocessor_config.json \
//	  -vocab vocab.json -merges merges.txt \
//	  -name NAME -license LICENSE -source URL -logit-scale 100 -out DIR
//
// The encoders are ONNX files with the inputs and outputs that Hugging
// Face's exports have (pixel_values, image_embeds; input_ids and perhaps
// attention_mask, text_embeds).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	ort "github.com/yalue/onnxruntime_go"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/bpe"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gen-embeddings:", err)
		os.Exit(1)
	}
}

func run() error {
	m := activity.Model{Input: "pixel_values", Output: "image_embeds", Embeddings: map[activity.Activity][]float32{}}
	library := flag.String("library", "/usr/lib/snoopy/libonnxruntime.so", "ONNX Runtime library")
	image := flag.String("image", "", "image encoder (ONNX)")
	text := flag.String("text", "", "text encoder (ONNX)")
	pre := flag.String("preprocessor", "", "preprocessor_config.json of the model")
	vocab := flag.String("vocab", "", "vocab.json of the CLIP tokenizer")
	merges := flag.String("merges", "", "merges.txt of the CLIP tokenizer")
	out := flag.String("out", "", "model directory to write")
	flag.StringVar(&m.Name, "name", "", "name of the model")
	flag.StringVar(&m.License, "license", "", "licence of the model")
	flag.StringVar(&m.Source, "source", "", "where the model comes from, with its revision")
	flag.Float64Var(&m.LogitScale, "logit-scale", 100, "the scale that the model was trained to (exponential of logit_scale)")
	flag.Parse()
	if *image == "" || *text == "" || *pre == "" || *vocab == "" || *merges == "" || *out == "" || m.Name == "" || m.License == "" {
		return errors.New("-image, -text, -preprocessor, -vocab, -merges, -out, -name and -license are required")
	}
	if err := preprocessing(*pre, &m); err != nil {
		return err
	}
	tok, err := tokenizer(*vocab, *merges)
	if err != nil {
		return err
	}
	_ = os.Setenv("ORT_DISABLE_TELEMETRY", "1")
	ort.SetSharedLibraryPath(*library)
	if err := ort.InitializeEnvironment(ort.WithLogLevelError()); err != nil {
		return err
	}
	defer func() { _ = ort.DestroyEnvironment() }()
	embed, err := textEncoder(*text)
	if err != nil {
		return err
	}
	for _, a := range activity.Activities {
		var all [][]float32
		for _, p := range activity.Prompts[a] {
			ids, err := tok.Encode(p)
			if err != nil {
				return err
			}
			e, err := embed(ids)
			if err != nil {
				return fmt.Errorf("%q: %w", p, err)
			}
			all = append(all, e)
		}
		if m.Embeddings[a], err = activity.Average(all); err != nil {
			return fmt.Errorf("%s: %w", a, err)
		}
	}
	if err := os.MkdirAll(*out, 0o755); err != nil { //nolint:gosec // not secret
		return err
	}
	m.Encoder = "image_encoder.onnx"
	dst := filepath.Join(*out, m.Encoder)
	if err := copyFile(*image, dst); err != nil {
		return err
	}
	if m.SHA256, err = activity.FileSHA256(dst); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, activity.ManifestName), append(b, '\n'), 0o644); err != nil { //nolint:gosec // not secret
		return err
	}
	_, err = activity.LoadModel(*out)
	return err
}

// preprocessing reads how the model wants its pictures.
func preprocessing(path string, m *activity.Model) error {
	b, err := os.ReadFile(path) //nolint:gosec // named on the command line
	if err != nil {
		return err
	}
	var c struct {
		Normalize bool            `json:"do_normalize"`
		Mean      [3]float32      `json:"image_mean"`
		Std       [3]float32      `json:"image_std"`
		Resample  int             `json:"resample"` // PIL's numbers
		Size      json.RawMessage `json:"size"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	m.Mean, m.Std = c.Mean, c.Std
	if !c.Normalize {
		m.Mean, m.Std = [3]float32{}, [3]float32{1, 1, 1}
	}
	switch c.Resample {
	case 2:
		m.Interpolation = activity.Bilinear
	case 3:
		m.Interpolation = activity.Bicubic
	default:
		return fmt.Errorf("%s: unsupported resample %d", path, c.Resample)
	}
	var s struct {
		Edge int `json:"shortest_edge"`
	}
	if json.Unmarshal(c.Size, &m.Size) != nil {
		if err := json.Unmarshal(c.Size, &s); err != nil || s.Edge == 0 {
			return fmt.Errorf("%s: unsupported size %s", path, c.Size)
		}
		m.Size = s.Edge
	}
	return nil
}

func tokenizer(vocab, merges string) (*bpe.Tokenizer, error) {
	v, err := os.Open(vocab) //nolint:gosec // named on the command line
	if err != nil {
		return nil, err
	}
	defer func() { _ = v.Close() }()
	g, err := os.Open(merges) //nolint:gosec // named on the command line
	if err != nil {
		return nil, err
	}
	defer func() { _ = g.Close() }()
	t, err := bpe.New(v, g)
	if err != nil {
		return nil, err
	}
	// As documented for CLIP; anything else is another tokenizer.
	got, err := t.Encode("a photo of a cat")
	if want := []int64{49406, 320, 1125, 539, 320, 2368, 49407}; err != nil || !slices.Equal(got, want) {
		return nil, fmt.Errorf("not the CLIP tokenizer: %v, %w", got, err)
	}
	return t, nil
}

func textEncoder(path string) (func([]int64) ([]float32, error), error) {
	in, out, err := ort.GetInputOutputInfo(path)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, i := range in {
		names = append(names, i.Name)
	}
	if !slices.ContainsFunc(out, func(i ort.InputOutputInfo) bool { return i.Name == "text_embeds" }) {
		return nil, fmt.Errorf("%s has no output text_embeds", path)
	}
	s, err := ort.NewDynamicAdvancedSession(path, names, []string{"text_embeds"}, nil)
	if err != nil {
		return nil, err
	}
	return func(ids []int64) ([]float32, error) {
		// Padded with zeros, as by OpenCLIP. The encoder reads the
		// embedding at the end token, before the padding.
		padded, mask := make([]int64, bpe.Context), make([]int64, bpe.Context)
		copy(padded, ids)
		for i := range ids {
			mask[i] = 1
		}
		var inputs []ort.Value
		for _, n := range names {
			data, ok := map[string][]int64{"input_ids": padded, "attention_mask": mask}[n]
			if !ok {
				return nil, fmt.Errorf("unknown input %s", n)
			}
			t, err := ort.NewTensor(ort.NewShape(1, bpe.Context), data)
			if err != nil {
				return nil, err
			}
			defer func() { _ = t.Destroy() }()
			inputs = append(inputs, t)
		}
		result := []ort.Value{nil}
		if err := s.Run(inputs, result); err != nil {
			return nil, err
		}
		defer func() { _ = result[0].Destroy() }()
		t, ok := result[0].(*ort.Tensor[float32])
		if !ok {
			return nil, errors.New("text_embeds is not float32")
		}
		return slices.Clone(t.GetData()), nil
	}, nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from) //nolint:gosec // named on the command line
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(to) //nolint:gosec // named on the command line
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
