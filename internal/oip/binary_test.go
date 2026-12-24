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
	"sync/atomic"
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

// refuseBinary answers binary bodies with code and, when json is set, JSON ones with a result.
func refuseBinary(t *testing.T, code int, json bool) (c *Client, binary, text *atomic.Int32) {
	binary, text = new(atomic.Int32), new(atomic.Int32)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerLength) != "" {
			binary.Add(1)
		} else if text.Add(1); json {
			io.WriteString(w, `{"outputs":[{"name":"y","shape":[1],"datatype":"FP32","data":[2.5]}]}`)
			return
		}
		http.Error(w, `{"error":"failed to parse the request JSON buffer"}`, code)
	}))
	t.Cleanup(s.Close)
	c, err := New(Options{BaseURL: s.URL, Binary: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, binary, text
}

func inferOne(c *Client) ([]Tensor, error) {
	m, _ := ParseModelRef("m")
	return c.Infer(context.Background(), m, []Tensor{{Name: "x", Shape: []int{1}, Data: []float32{1}}}, []OutputSpec{{Name: "y", MaxElements: 1}})
}

// A server without the extension refuses the body: the call goes through as JSON, and after two of them the client
// stays with JSON.
func TestBinaryRefusedFallsBackToJSON(t *testing.T) {
	for _, code := range binaryRefused {
		c, binary, text := refuseBinary(t, code, true)
		for i := range 4 {
			if out, err := inferOne(c); err != nil || out[0].Data[0] != 2.5 {
				t.Fatalf("%d: call %d: %v %v", code, i, out, err)
			}
			if want := i >= 1; c.BinaryRefused() != want || c.Binary() == want {
				t.Errorf("%d: after call %d: refused %v, binary %v", code, i, c.BinaryRefused(), c.Binary())
			}
		}
		if binary.Load() != 2 || text.Load() != 4 {
			t.Errorf("%d: %d binary and %d JSON calls, want 2 and 4", code, binary.Load(), text.Load())
		}
	}
}

// A server that refuses the input in both forms has a reason of its own: the setting is not blamed and stays.
func TestBinaryAndJSONRefused(t *testing.T) {
	c, _, _ := refuseBinary(t, 422, false)
	for range 3 {
		_, err := inferOne(c)
		var se *StatusError
		if !errors.As(err, &se) || se.Code != 422 || strings.Contains(err.Error(), "infer_binary") {
			t.Fatalf("%v", err)
		}
	}
	if !c.Binary() {
		t.Error("the client gave up binary tensors")
	}
}
