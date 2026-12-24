package oip

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// binaryEcho answers with the input's values under the requested name, in both
// directions as raw bytes.
func binaryEcho(t *testing.T, change func(h http.Header, head, tail []byte) ([]byte, []byte)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n, err := strconv.Atoi(r.Header.Get(headerLength))
		if err != nil || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("headers %v", r.Header)
			return
		}
		var q struct {
			Inputs []struct {
				Shape      []int
				Datatype   string
				Parameters map[string]int `json:"parameters"`
			}
			Outputs    []struct{ Name string }
			Parameters map[string]bool
		}
		if err := json.Unmarshal(b[:n], &q); err != nil || !q.Parameters["binary_data_output"] || q.Inputs[0].Parameters["binary_data_size"] != len(b)-n || q.Inputs[0].Datatype != "FP32" {
			t.Errorf("request %s: %v", b[:n], err)
			return
		}
		out := []map[string]any{
			{"name": "other", "shape": []int{3}, "datatype": "UINT8", "parameters": map[string]int{"binary_data_size": 3}},
			{"name": q.Outputs[0].Name, "shape": q.Inputs[0].Shape, "datatype": "FP32", "parameters": map[string]int{"binary_data_size": len(b) - n}},
		}
		head, _ := json.Marshal(map[string]any{"outputs": out})
		tail := append([]byte{1, 2, 3}, b[n:]...)
		if change != nil {
			head, tail = change(w.Header(), head, tail)
		}
		if w.Header().Get(headerLength) == "" {
			w.Header().Set(headerLength, strconv.Itoa(len(head)))
		}
		w.Write(append(head, tail...))
	}))
}

func binaryInfer(t *testing.T, s *httptest.Server, max int) ([]Tensor, error) {
	defer s.Close()
	c, err := New(Options{BaseURL: s.URL, Binary: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m, _ := ParseModelRef("m")
	return c.Infer(context.Background(), m, []Tensor{{Name: "x", Shape: []int{2, 3}, Data: []float32{0, -1.5, math.MaxFloat32, 1e-40, 0.1, 7}}}, []OutputSpec{{Name: "y", MaxElements: max}})
}

func TestBinaryRoundTrip(t *testing.T) {
	out, err := binaryInfer(t, binaryEcho(t, nil), 6)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out[0].Shape, []int{2, 3}) || !slices.Equal(out[0].Data, []float32{0, -1.5, math.MaxFloat32, 1e-40, 0.1, 7}) {
		t.Fatalf("got %+v", out)
	}
}

func TestBinaryBadResponses(t *testing.T) {
	nan := binary.LittleEndian.AppendUint32(nil, math.Float32bits(float32(math.NaN())))
	for name, f := range map[string]func(h http.Header, head, tail []byte) ([]byte, []byte){
		"short":      func(_ http.Header, h, b []byte) ([]byte, []byte) { return h, b[:len(b)-1] },
		"long":       func(_ http.Header, h, b []byte) ([]byte, []byte) { return h, append(b, 0) },
		"not finite": func(_ http.Header, h, b []byte) ([]byte, []byte) { return h, append(b[:len(b)-4:len(b)-4], nan...) },
		"negative": func(_ http.Header, h, b []byte) ([]byte, []byte) {
			return bytes.ReplaceAll(h, []byte(`size":24`), []byte(`size":-4`)), b
		},
		"other size": func(_ http.Header, h, b []byte) ([]byte, []byte) {
			return bytes.ReplaceAll(h, []byte(`size":24`), []byte(`size":20`)), b[:len(b)-4]
		},
		"header big":  func(x http.Header, h, b []byte) ([]byte, []byte) { x.Set(headerLength, "99999"); return h, b },
		"header text": func(x http.Header, h, b []byte) ([]byte, []byte) { x.Set(headerLength, "x"); return h, b },
	} {
		if _, err := binaryInfer(t, binaryEcho(t, f), 6); !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := binaryInfer(t, binaryEcho(t, nil), 5); !errors.Is(err, ErrBadResponse) {
		t.Errorf("more values than allowed: %v", err)
	}
}

// A server that ignores binary_data_output answers in JSON: that is read too.
func TestBinaryAskedJSONAnswered(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"outputs":[{"name":"y","shape":[2],"datatype":"FP32","data":[1,2.5]}]}`)
	}))
	out, err := binaryInfer(t, s, 6)
	if err != nil || !slices.Equal(out[0].Data, []float32{1, 2.5}) {
		t.Fatalf("%v %v", out, err)
	}
}

// A server without the extension refuses the body; the error names the setting.
func TestBinaryRefusedNamesTheSetting(t *testing.T) {
	for _, code := range binaryRefused {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"failed to parse the request JSON buffer"}`, code)
		}))
		_, err := binaryInfer(t, s, 6)
		var se *StatusError
		if !errors.As(err, &se) || se.Code != code || !strings.Contains(err.Error(), "infer_binary") {
			t.Errorf("%d: %v", code, err)
		}
	}
}
