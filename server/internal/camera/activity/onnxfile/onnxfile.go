// Package onnxfile reads what an ONNX model expects and returns, and cuts one
// of several networks out of it, such as the image encoder out of a file with
// both encoders of a CLIP model. It knows only the parts of the format that
// it needs (https://github.com/onnx/onnx/blob/main/onnx/onnx.proto) and
// copies everything else as it is.
package onnxfile

import (
	"errors"
	"fmt"
	"io"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
)

// Element types of tensors.
const (
	Float32 = 1
	Int32   = 6
	Int64   = 7
)

// Dynamic is the size of a dimension that the file leaves open.
const Dynamic = -1

// maxDepth bounds graphs within nodes within graphs.
const maxDepth = 16

// Value is an input or output.
type Value struct {
	Name string
	Elem int     // element type, as in TensorProto.DataType
	Dims []int64 // or Dynamic
}

// Model is a parsed file. It refers to the bytes it was parsed from.
type Model struct {
	Inputs, Outputs []Value
	// External means that the weights are in other files.
	External bool

	parts []part // everything but the graph, which has no raw bytes here
	graph []part
	nodes []node
}

// part is one field of a message.
type part struct {
	field protowire.Number
	raw   []byte // with its tag
	body  []byte // without tag and length; nil for numbers
	name  string // of what a field of a graph defines
}

type node struct {
	raw           []byte
	uses, defines []string
}

// Fields of the messages in onnx.proto.
const (
	modelGraph = 7

	graphNode        = 1
	graphInitializer = 5
	graphInput       = 11
	graphOutput      = 12
	graphValueInfo   = 13
	graphAnnotation  = 14
	graphSparse      = 15
)

// split returns the fields of a message.
func split(b []byte) ([]part, error) {
	var out []part
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		p := part{field: num, raw: b[:n+m]}
		if typ == protowire.BytesType {
			p.body, _ = protowire.ConsumeBytes(b[n:])
		}
		out = append(out, p)
		b = b[n+m:]
	}
	return out, nil
}

// number returns the value of a numeric field.
func (p part) number() int64 {
	_, _, n := protowire.ConsumeTag(p.raw)
	v, n := protowire.ConsumeVarint(p.raw[n:])
	if n < 0 {
		return 0
	}
	return int64(v) //nolint:gosec // int64 fields are stored like this
}

// find returns the last field with a number, which is the one that counts.
func find(b []byte, field protowire.Number) (part, error) {
	parts, err := split(b)
	if err != nil {
		return part{}, err
	}
	for _, p := range slices.Backward(parts) {
		if p.field == field {
			return p, nil
		}
	}
	return part{}, nil
}

// Parse reads a model.
func Parse(b []byte) (*Model, error) {
	m, err := parse(b)
	if err != nil {
		return nil, fmt.Errorf("not an ONNX model: %w", err)
	}
	return m, nil
}

func parse(b []byte) (*Model, error) {
	m := new(Model)
	parts, err := split(b)
	if err != nil {
		return nil, err
	}
	var graph []byte
	for _, p := range parts {
		if p.field == modelGraph {
			if graph != nil {
				return nil, errors.New("more than one graph")
			}
			graph, p.raw, p.body = p.body, nil, nil
		}
		m.parts = append(m.parts, p)
	}
	if graph == nil {
		return nil, errors.New("no graph")
	}
	if m.graph, err = split(graph); err != nil {
		return nil, err
	}
	stored := map[string]bool{}
	for i := range m.graph {
		p := &m.graph[i]
		switch p.field {
		case graphNode:
			n, err := parseNode(p.body, 0)
			if err != nil {
				return nil, err
			}
			n.raw = p.raw
			m.nodes = append(m.nodes, n)
		case graphInitializer, graphSparse:
			if err := m.initializer(p); err != nil {
				return nil, err
			}
			stored[p.name] = true
		case graphInput, graphOutput, graphValueInfo:
			v, err := parseValue(p.body)
			if err != nil {
				return nil, err
			}
			switch p.name = v.Name; p.field {
			case graphInput:
				m.Inputs = append(m.Inputs, v)
			case graphOutput:
				m.Outputs = append(m.Outputs, v)
			}
		}
	}
	// Old files list their weights as inputs, too.
	m.Inputs = slices.DeleteFunc(m.Inputs, func(v Value) bool { return stored[v.Name] })
	return m, nil
}

// initializer finds a weight's name, and whether it is in this file.
func (m *Model) initializer(p *part) error {
	tensor := p.body
	if p.field == graphSparse { // named like its values
		v, err := find(p.body, 1)
		if err != nil {
			return err
		}
		tensor = v.body
	}
	fields, err := split(tensor)
	if err != nil {
		return err
	}
	for _, f := range fields {
		switch f.field {
		case 8:
			p.name = string(f.body)
		case 14: // data_location: EXTERNAL
			m.External = m.External || f.number() == 1
		}
	}
	return nil
}

func parseNode(b []byte, depth int) (n node, err error) {
	parts, err := split(b)
	if err != nil {
		return n, err
	}
	for _, p := range parts {
		switch p.field {
		case 1:
			n.uses = append(n.uses, string(p.body))
		case 2:
			n.defines = append(n.defines, string(p.body))
		case 5: // attribute; 6 and 11 are graphs in it
			attribute, err := split(p.body)
			if err != nil {
				return n, err
			}
			for _, a := range attribute {
				if a.field != 6 && a.field != 11 {
					continue
				}
				names, err := usedBy(a.body, depth+1)
				if err != nil {
					return n, err
				}
				n.uses = append(n.uses, names...)
			}
		}
	}
	return n, nil
}

// usedBy returns every name that the nodes and outputs of an inner graph
// refer to. Those that it defines itself are among them, which does no harm.
func usedBy(graph []byte, depth int) ([]string, error) {
	if depth > maxDepth {
		return nil, errors.New("graphs nested too deeply")
	}
	parts, err := split(graph)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range parts {
		switch p.field {
		case graphNode:
			n, err := parseNode(p.body, depth)
			if err != nil {
				return nil, err
			}
			names = append(names, n.uses...)
		case graphOutput:
			v, err := parseValue(p.body)
			if err != nil {
				return nil, err
			}
			names = append(names, v.Name)
		}
	}
	return names, nil
}

// parseValue reads a ValueInfoProto: name = 1, type = 2 {tensor_type = 1
// {elem_type = 1, shape = 2 {dim = 1 {dim_value = 1}}}}.
func parseValue(b []byte) (v Value, err error) {
	name, err := find(b, 1)
	if err != nil {
		return v, err
	}
	v.Name = string(name.body)
	typ, err := find(b, 2)
	if err != nil {
		return v, err
	}
	tensor, err := find(typ.body, 1)
	if err != nil {
		return v, err
	}
	elem, err := find(tensor.body, 1)
	if err != nil {
		return v, err
	}
	if elem.raw != nil {
		v.Elem = int(elem.number())
	}
	shape, err := find(tensor.body, 2)
	if err != nil {
		return v, err
	}
	dims, err := split(shape.body)
	if err != nil {
		return v, err
	}
	for _, d := range dims {
		if d.field != 1 {
			continue
		}
		size, err := find(d.body, 1)
		if err != nil {
			return v, err
		}
		n := int64(Dynamic)
		if size.raw != nil {
			n = size.number()
		}
		v.Dims = append(v.Dims, n)
	}
	return v, nil
}

// Extract writes the part of the model that computes the outputs from the
// inputs, without any other weights.
func (m *Model) Extract(w io.Writer, inputs, outputs []string) error {
	needed := map[string]bool{}
	for _, o := range outputs {
		if !slices.ContainsFunc(m.Outputs, func(v Value) bool { return v.Name == o }) {
			return fmt.Errorf("the model has no output %q", o)
		}
		needed[o] = true
	}
	given := map[string]bool{}
	for _, i := range inputs {
		if !slices.ContainsFunc(m.Inputs, func(v Value) bool { return v.Name == i }) {
			return fmt.Errorf("the model has no input %q", i)
		}
		given[i] = true
	}
	// Nodes come after those whose results they use.
	keep, made := make([]bool, len(m.nodes)), map[string]bool{}
	for i, n := range slices.Backward(m.nodes) {
		if !slices.ContainsFunc(n.defines, func(s string) bool { return s != "" && needed[s] && !given[s] }) {
			continue
		}
		keep[i] = true
		for _, s := range n.defines {
			made[s] = true
		}
		for _, s := range n.uses {
			needed[s] = true
		}
	}
	for _, v := range m.Inputs {
		if needed[v.Name] && !given[v.Name] && !made[v.Name] {
			return fmt.Errorf("output %q also depends on the input %q", outputs, v.Name)
		}
	}
	var graph [][]byte
	size, n := 0, 0
	for _, p := range m.graph {
		raw := p.raw
		switch p.field {
		case graphNode:
			if !keep[n] {
				raw = nil
			}
			n++
		case graphInitializer, graphSparse, graphValueInfo:
			if !needed[p.name] {
				raw = nil
			}
		case graphInput:
			if !given[p.name] && (!needed[p.name] || made[p.name]) {
				raw = nil
			}
		case graphOutput:
			if !slices.Contains(outputs, p.name) {
				raw = nil
			}
		case graphAnnotation:
			raw = nil
		}
		graph = append(graph, raw)
		size += len(raw)
	}
	for _, p := range m.parts {
		if p.field != modelGraph {
			if _, err := w.Write(p.raw); err != nil {
				return err
			}
			continue
		}
		head := protowire.AppendTag(nil, modelGraph, protowire.BytesType)
		if _, err := w.Write(protowire.AppendVarint(head, uint64(size))); err != nil { //nolint:gosec // a length
			return err
		}
		for _, raw := range graph {
			if _, err := w.Write(raw); err != nil {
				return err
			}
		}
	}
	return nil
}
