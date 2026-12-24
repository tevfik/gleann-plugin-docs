package oip

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// headerLength carries the size of the JSON part of a body with binary data.
const headerLength = "Inference-Header-Content-Length"

// binaryRefused holds the statuses a server without the extension may give a
// binary request.
var binaryRefused = []int{400, 415, 422, 500, 501}

// binaryRefusals is how many refused binary calls in a row, each answered as
// JSON, show that the server has no such extension: one may be a hiccup.
const binaryRefusals = 2

type binaryParams struct {
	Size *int64 `json:"binary_data_size,omitempty"`
}

// encodeBinary builds a request with the values as little-endian float32 after
// the JSON part. It returns the body and the size of the JSON part.
func encodeBinary(inputs []Tensor, outputs []string) ([]byte, int, error) {
	type in struct {
		Name       string       `json:"name"`
		Shape      []int        `json:"shape"`
		Datatype   string       `json:"datatype"`
		Parameters binaryParams `json:"parameters"`
	}
	type name struct {
		Name string `json:"name"`
	}
	req := struct {
		Inputs     []in            `json:"inputs"`
		Outputs    []name          `json:"outputs"`
		Parameters map[string]bool `json:"parameters"`
	}{Inputs: []in{}, Outputs: []name{}, Parameters: map[string]bool{"binary_data_output": true}}
	total := 0
	for _, t := range inputs {
		n, err := Elements(t.Shape)
		if err != nil {
			return nil, 0, fmt.Errorf("input %q: %w", t.Name, err)
		}
		if n != len(t.Data) {
			return nil, 0, fmt.Errorf("input %q: shape %v holds %d values, got %d", t.Name, t.Shape, n, len(t.Data))
		}
		size := int64(n) * 4
		req.Inputs = append(req.Inputs, in{t.Name, t.Shape, datatypeFP32, binaryParams{&size}})
		total += n * 4
	}
	for _, o := range outputs {
		req.Outputs = append(req.Outputs, name{o})
	}
	head, err := json.Marshal(req)
	if err != nil {
		return nil, 0, err
	}
	b := make([]byte, len(head), len(head)+total)
	copy(b, head)
	for _, t := range inputs {
		for _, v := range t.Data {
			if f := float64(v); math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, 0, fmt.Errorf("input %q holds a value that is not finite", t.Name)
			}
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
		}
	}
	return b, len(head), nil
}

// decodeReply reads a response in the form its header declares: JSON, or a JSON
// part and the values of its outputs after it, in their order.
func decodeReply(r *reply, want []OutputSpec) ([]Tensor, error) {
	h := r.header.Get(headerLength)
	if h == "" {
		return decodeResponse(r.body, want)
	}
	n, err := strconv.Atoi(h)
	if err != nil || n < 0 || n > len(r.body) {
		return nil, fmt.Errorf("%w: %s is not the size of the JSON part", ErrBadResponse, headerLength)
	}
	var resp struct {
		Outputs []struct {
			wireOutput
			Parameters binaryParams `json:"parameters"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(r.body[:n], &resp); err != nil {
		return nil, fmt.Errorf("%w: the JSON part of the response is not valid", ErrBadResponse)
	}
	rest := r.body[n:]
	outputs := make([]wireOutput, len(resp.Outputs))
	for i, o := range resp.Outputs {
		outputs[i] = o.wireOutput
		if o.Parameters.Size == nil {
			continue
		}
		size := *o.Parameters.Size
		if size < 0 || size > int64(len(rest)) {
			return nil, fmt.Errorf("%w: output %q declares %d bytes, %d are left", ErrBadResponse, o.Name, size, len(rest))
		}
		if o.Datatype == datatypeFP32 {
			if size%4 != 0 {
				return nil, fmt.Errorf("%w: output %q has %d bytes, not whole FP32 values", ErrBadResponse, o.Name, size)
			}
			v := make([]float32, size/4)
			for k := range v {
				v[k] = math.Float32frombits(binary.LittleEndian.Uint32(rest[4*k:]))
				if f := float64(v[k]); math.IsNaN(f) || math.IsInf(f, 0) {
					return nil, fmt.Errorf("%w: output %q holds a value that is not finite", ErrBadResponse, o.Name)
				}
			}
			outputs[i].Data.v = v
		}
		rest = rest[size:]
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("%w: %d bytes after the last output", ErrBadResponse, len(rest))
	}
	return checkOutputs(outputs, want)
}
