package onnxfile

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"snoopy/internal/camera/activity/activitytest"
)

func extract(t *testing.T, m *Model, in, out []string) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := m.Extract(&b, in, out); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestExtract(t *testing.T) {
	n := activitytest.Usual
	whole := activitytest.Model(activitytest.Vision(n, 16), activitytest.Text(n, 8))
	m, err := Parse(whole)
	if err != nil {
		t.Fatal(err)
	}
	want := []Value{{n.Pixels, Float32, []int64{Dynamic, 3, 16, 16}}, {n.Mask, Int64, []int64{Dynamic, 8}}, {n.Tokens, Int64, []int64{Dynamic, 8}}}
	if !reflect.DeepEqual(m.Inputs, want) || len(m.Outputs) != 2 || m.External {
		t.Errorf("%+v", m)
	}
	// Nothing of the other encoder is left, and the order does not change.
	if got := extract(t, m, []string{n.Pixels}, []string{n.Image}); !bytes.Equal(got, activitytest.Model(activitytest.Vision(n, 16))) {
		t.Errorf("image encoder: %q", got)
	}
	if got := extract(t, m, []string{n.Tokens, n.Mask}, []string{n.Text}); !bytes.Equal(got, activitytest.Model(activitytest.Text(n, 8))) {
		t.Errorf("text encoder: %q", got)
	}
	// It can be cut in the middle only where there is an input.
	for name, c := range map[string][2][]string{
		"no such input":  {{"pixels"}, {n.Image}},
		"no such output": {{n.Pixels}, {"image"}},
		"missing input":  {{n.Tokens}, {n.Text}},
		"wrong input":    {{n.Pixels}, {n.Text}},
	} {
		if err := m.Extract(new(bytes.Buffer), c[0], c[1]); err == nil {
			t.Errorf("%s: extracted", name)
		}
	}
}

// What a graph within a node refers to is needed, too, and so is an
// initializer that an old file also lists as an input.
func TestInnerGraphsAndOldInputs(t *testing.T) {
	f := activitytest.Field
	inner := slices.Concat(activitytest.Node("Add", []string{"x", "captured"}, []string{"y"}), activitytest.Output("y", 1, 1))
	branch := slices.Concat(f(1, "then_branch"), f(6, inner), f(20, 5))
	parts := [][]byte{
		activitytest.Node("Neg", []string{"stored"}, []string{"captured"}),
		activitytest.Node("Neg", []string{"stored"}, []string{"unused"}),
		activitytest.Node("If", []string{"x"}, []string{"out"}, branch),
		activitytest.Weights("stored", []float32{1}, 1), activitytest.Weights("spare", []float32{1}, 1),
		activitytest.Input("x", 1, 1), activitytest.Input("stored", 1, 1), activitytest.Input("spare", 1, 1),
		activitytest.Output("out", 1, 1), activitytest.Output("unused", 1, 1),
	}
	m, err := Parse(activitytest.Model(parts...))
	if err != nil || len(m.Inputs) != 1 {
		t.Fatal(m, err)
	}
	want := activitytest.Model(parts[0], parts[2], parts[3], parts[5], parts[6], parts[8])
	if got := extract(t, m, []string{"x"}, []string{"out"}); !bytes.Equal(got, want) {
		t.Errorf("%q\nwant %q", got, want)
	}
}

func TestExternalWeights(t *testing.T) {
	f := activitytest.Field
	m, err := Parse(activitytest.Model(f(5, slices.Concat(f(8, "w"), f(14, 1)))))
	if err != nil || !m.External {
		t.Error(m, err)
	}
}

func TestBrokenFiles(t *testing.T) {
	whole := activitytest.Model(activitytest.Vision(activitytest.Usual, 16))
	for i := range len(whole) {
		m, err := Parse(whole[:i])
		if err == nil && len(m.Outputs) > 0 && i < 200 {
			t.Errorf("the first %d bytes are a model", i)
		}
		b := bytes.Clone(whole)
		b[i] ^= 0xff
		if m, err := Parse(b); err == nil { // must not panic
			_ = m.Extract(new(bytes.Buffer), []string{"pixel_values"}, []string{"image_embeds"})
		}
	}
	for _, s := range []string{"", "<!DOCTYPE html>", "version https://git-lfs.github.com/spec/v1\n"} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%q is a model", s)
		}
	}
	deep := activitytest.Output("y", 1, 1)
	for range 40 {
		deep = activitytest.Node("If", nil, []string{"y"}, slices.Concat(activitytest.Field(1, "then_branch"), activitytest.Field(6, deep)))
	}
	if _, err := Parse(activitytest.Model(deep)); err == nil || !strings.Contains(err.Error(), "deep") {
		t.Errorf("nested: %v", err)
	}
}
