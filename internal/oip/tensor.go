package oip

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Tensor is a dense FP32 tensor in row-major order.
type Tensor struct {
	Name  string
	Shape []int
	Data  []float32
}

// Elements is the product of the dimensions, or an error for a negative
// dimension or an overflow.
func Elements(shape []int) (int, error) {
	n := 1
	for _, d := range shape {
		if d < 0 {
			return 0, fmt.Errorf("negative dimension in shape %v", shape)
		}
		if d != 0 && n > math.MaxInt/d {
			return 0, fmt.Errorf("shape %v overflows", shape)
		}
		n *= d
	}
	return n, nil
}

// datatypeFP32 is the only datatype the JSON encoding carries here.
const datatypeFP32 = "FP32"

// encodeRequest builds the JSON inference request. Floats are written with the
// shortest text that reads back as the same float32, so the round trip is exact.
func encodeRequest(inputs []Tensor, outputs []string) ([]byte, error) {
	size := 64
	for _, t := range inputs {
		size += len(t.Data)*12 + 128
	}
	b := make([]byte, 0, size)
	b = append(b, `{"inputs":[`...)
	for i, t := range inputs {
		n, err := Elements(t.Shape)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", t.Name, err)
		}
		if n != len(t.Data) {
			return nil, fmt.Errorf("input %q: shape %v holds %d values, got %d", t.Name, t.Shape, n, len(t.Data))
		}
		if i > 0 {
			b = append(b, ',')
		}
		name, _ := json.Marshal(t.Name)
		b = append(b, `{"name":`...)
		b = append(b, name...)
		b = append(b, `,"shape":[`...)
		for j, d := range t.Shape {
			if j > 0 {
				b = append(b, ',')
			}
			b = strconv.AppendInt(b, int64(d), 10)
		}
		b = append(b, `],"datatype":"FP32","data":[`...)
		for j, v := range t.Data {
			f := float64(v)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fmt.Errorf("input %q holds a value that is not finite", t.Name)
			}
			if j > 0 {
				b = append(b, ',')
			}
			b = strconv.AppendFloat(b, f, 'g', -1, 32)
		}
		b = append(b, `]}`...)
	}
	b = append(b, `],"outputs":[`...)
	for i, name := range outputs {
		if i > 0 {
			b = append(b, ',')
		}
		n, _ := json.Marshal(name)
		b = append(b, `{"name":`...)
		b = append(b, n...)
		b = append(b, '}')
	}
	return append(b, `]}`...), nil
}

// floatData decodes a JSON "data" member: a flat or nested array of numbers.
// It parses each literal straight to float32 (never through float64, which
// could round twice) and never builds an intermediate []any.
type floatData struct{ v []float32 }

func (d *floatData) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if string(b) == "null" {
		return nil
	}
	if len(b) == 0 || b[0] != '[' {
		return fmt.Errorf("data is not an array")
	}
	// One value per comma at least: a safe, cheap capacity bound. Every output
	// in the body is decoded this way, requested or not, before decodeResponse
	// checks its shape, so memory stays within about the size of the body,
	// which the request already limits.
	out := make([]float32, 0, bytes.Count(b, []byte{','})+1)
	depth := 0
	for i := 0; i < len(b); {
		switch c := b[i]; c {
		case '[':
			depth++
			i++
		case ']':
			depth--
			i++
		case ',', ' ', '\t', '\n', '\r':
			i++
		default:
			j := i
			for j < len(b) && b[j] != ',' && b[j] != ']' && b[j] != '[' && b[j] != ' ' && b[j] != '\n' && b[j] != '\t' && b[j] != '\r' {
				j++
			}
			f, err := strconv.ParseFloat(string(b[i:j]), 32)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return fmt.Errorf("data holds a value that is not a finite number")
			}
			out = append(out, float32(f))
			i = j
		}
		if depth < 0 {
			return fmt.Errorf("data is not well formed")
		}
	}
	if depth != 0 {
		return fmt.Errorf("data is not well formed")
	}
	d.v = out
	return nil
}

type wireOutput struct {
	Name     string    `json:"name"`
	Shape    []int64   `json:"shape"`
	Datatype string    `json:"datatype"`
	Data     floatData `json:"data"`
}

// decodeResponse reads the outputs named in want, checking declared datatype,
// shape and value count against the limits the request implies.
func decodeResponse(body []byte, want []OutputSpec) ([]Tensor, error) {
	var resp struct {
		Outputs []wireOutput `json:"outputs"`
		Error   string       `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("%w: the response is not valid JSON", ErrBadResponse)
	}
	return checkOutputs(resp.Outputs, want)
}

// checkOutputs picks the outputs named in want and checks them.
func checkOutputs(outputs []wireOutput, want []OutputSpec) ([]Tensor, error) {
	out := make([]Tensor, len(want))
	for i, spec := range want {
		var got *wireOutput
		for k := range outputs {
			if outputs[k].Name == spec.Name {
				got = &outputs[k]
				break
			}
		}
		if got == nil {
			return nil, fmt.Errorf("%w: output %q is missing from the response", ErrBadResponse, spec.Name)
		}
		if got.Datatype != datatypeFP32 {
			return nil, fmt.Errorf("%w: output %q has datatype %q, want FP32", ErrBadResponse, spec.Name, got.Datatype)
		}
		shape := make([]int, len(got.Shape))
		for k, d := range got.Shape {
			if d < 0 || d > math.MaxInt32 {
				return nil, fmt.Errorf("%w: output %q declares an invalid shape", ErrBadResponse, spec.Name)
			}
			shape[k] = int(d)
		}
		n, err := Elements(shape)
		if err != nil {
			return nil, fmt.Errorf("%w: output %q: %v", ErrBadResponse, spec.Name, err)
		}
		if spec.MaxElements > 0 && n > spec.MaxElements {
			return nil, fmt.Errorf("%w: output %q declares %d values, more than the %d the request allows", ErrBadResponse, spec.Name, n, spec.MaxElements)
		}
		if len(got.Data.v) != n {
			return nil, fmt.Errorf("%w: output %q declares shape %v (%d values) but carries %d", ErrBadResponse, spec.Name, shape, n, len(got.Data.v))
		}
		out[i] = Tensor{Name: spec.Name, Shape: shape, Data: got.Data.v}
	}
	return out, nil
}
