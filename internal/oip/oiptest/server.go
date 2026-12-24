// Package oiptest is a fake Open Inference Protocol (KServe V2) server for
// tests: deterministic models served over httptest, with hooks to inject
// failures and a record of every request.
package oiptest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

const headerLength = "Inference-Header-Content-Length"

// Model is one served model.
type Model struct {
	Inputs, Outputs []oip.TensorMeta
	// Infer answers a request. A non-nil error becomes HTTP 400 with its text.
	Infer func(in map[string]oip.Tensor) ([]oip.Tensor, error)
}

// Request is one request the server saw.
type Request struct {
	Method, Path string
	Header       http.Header
}

// Server is the fake. Configure it before the first request; the exported
// atomics and Intercept may change at any time.
type Server struct {
	*httptest.Server

	// Models by "name" or "name@version" (the path /v2/models/name/versions/version).
	Models map[string]*Model
	// NotReady makes /v2/health/ready answer 503.
	NotReady atomic.Bool
	// NoModelReady makes /v2/models/{n}/ready answer 404 (an older server).
	NoModelReady atomic.Bool
	// NoBinary makes the server ignore the binary tensor data extension.
	NoBinary atomic.Bool
	// Intercept, when set, sees every request first; returning true means it answered.
	Intercept func(w http.ResponseWriter, r *http.Request) bool

	fault atomic.Value // string: see SetFault

	mu   sync.Mutex
	reqs []Request
	gone map[string]bool
}

// SetModel replaces (or adds) a model while the server runs, as a rollout that swaps what a name serves does.
func (s *Server) SetModel(name string, m *Model) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Models[name] = m
}

// SetFault makes the server misbehave the way a misconfigured one does, until SetFault("") undoes it:
//
//	unauthorized    every request answers 401
//	redirect        every request answers 302
//	model_missing   every model endpoint answers 404
//	model_mismatch  the metadata of every model describes no tensors
func (s *Server) SetFault(kind string) { s.fault.Store(kind) }

// Unload makes the server answer 404 for every endpoint of the named models
// ("name" or "name@version"), as a server does after a model is unloaded or a
// rollout replaces it, while /v2/health/ready stays 200. Reload undoes it.
func (s *Server) Unload(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone == nil {
		s.gone = map[string]bool{}
	}
	for _, n := range names {
		s.gone[n] = true
	}
}

// Reload serves the named models again.
func (s *Server) Reload(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range names {
		delete(s.gone, n)
	}
}

func (s *Server) isGone(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gone[key]
}

// New starts a server for models; it is closed with the test.
func New(t interface {
	Cleanup(func())
	Helper()
}, models map[string]*Model) *Server {
	t.Helper()
	s := &Server{Models: models}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Requests returns a copy of the request log.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.reqs...)
}

// Count is the number of requests whose "METHOD path" ends with suffix.
func (s *Server) Count(method, suffix string) int {
	n := 0
	for _, r := range s.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			n++
		}
	}
	return n
}

// Infers is the number of inference calls so far.
func (s *Server) Infers() int { return s.Count(http.MethodPost, "/infer") }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.reqs = append(s.reqs, Request{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone()})
	s.mu.Unlock()
	if s.Intercept != nil && s.Intercept(w, r) {
		return
	}
	fault, _ := s.fault.Load().(string)
	switch fault {
	case "unauthorized":
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	case "redirect":
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
		return
	case "model_missing":
		if strings.HasPrefix(r.URL.Path, "/v2/models/") {
			writeJSON(w, 404, map[string]any{"error": "model not found"})
			return
		}
	case "model_mismatch":
		if strings.HasPrefix(r.URL.Path, "/v2/models/") && strings.Count(strings.TrimPrefix(r.URL.Path, "/v2/models/"), "/") == 0 {
			writeJSON(w, 200, map[string]any{"name": "other", "platform": "onnxruntime_onnx", "inputs": []any{}, "outputs": []any{}})
			return
		}
	}
	p := r.URL.Path
	switch {
	case p == "/v2" || p == "/v2/":
		writeJSON(w, 200, map[string]any{"name": "oiptest", "version": "0", "extensions": []string{}})
		return
	case p == "/v2/health/live":
		w.WriteHeader(200)
		return
	case p == "/v2/health/ready":
		if s.NotReady.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(200)
		return
	case !strings.HasPrefix(p, "/v2/models/"):
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(p, "/v2/models/")
	parts := strings.Split(rest, "/")
	key := parts[0]
	parts = parts[1:]
	if len(parts) >= 2 && parts[0] == "versions" {
		key += "@" + parts[1]
		parts = parts[2:]
	}
	s.mu.Lock()
	m := s.Models[key]
	s.mu.Unlock()
	if s.isGone(key) {
		m = nil
	}
	if m == nil {
		writeJSON(w, 404, map[string]any{"error": fmt.Sprintf("model %s not found", key)})
		return
	}
	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"name": parts0(key), "platform": "onnxruntime_onnx", "inputs": m.Inputs, "outputs": m.Outputs})
	case len(parts) == 1 && parts[0] == "ready":
		if s.NoModelReady.Load() {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(200)
	case len(parts) == 1 && parts[0] == "infer" && r.Method == http.MethodPost:
		s.infer(w, r, m)
	default:
		http.NotFound(w, r)
	}
}

func parts0(key string) string { n, _, _ := strings.Cut(key, "@"); return n }

func (s *Server) infer(w http.ResponseWriter, r *http.Request, m *Model) {
	var req struct {
		Inputs []struct {
			Name     string    `json:"name"`
			Shape    []int     `json:"shape"`
			Datatype string    `json:"datatype"`
			Data     []float32 `json:"data"`
			Params   struct {
				Size int `json:"binary_data_size"`
			} `json:"parameters"`
		} `json:"inputs"`
		Outputs []struct {
			Name string `json:"name"`
		} `json:"outputs"`
		Params struct {
			Binary bool `json:"binary_data_output"`
		} `json:"parameters"`
	}
	body, _ := io.ReadAll(r.Body)
	head := body
	if h := r.Header.Get(headerLength); h != "" && !s.NoBinary.Load() {
		n, err := strconv.Atoi(h)
		if err != nil || n < 0 || n > len(body) {
			writeJSON(w, 400, map[string]any{"error": "bad " + headerLength})
			return
		}
		head, body = body[:n], body[n:]
	}
	if err := json.Unmarshal(head, &req); err != nil {
		writeJSON(w, 400, map[string]any{"error": "bad request: " + err.Error()})
		return
	}
	in := map[string]oip.Tensor{}
	for _, t := range req.Inputs {
		if n := t.Params.Size; n > 0 {
			if n > len(body) || n%4 != 0 {
				writeJSON(w, 400, map[string]any{"error": "binary data is too short"})
				return
			}
			t.Data = make([]float32, n/4)
			_ = binary.Read(bytes.NewReader(body[:n]), binary.LittleEndian, t.Data)
			body = body[n:]
		}
		if t.Datatype != "FP32" {
			writeJSON(w, 400, map[string]any{"error": "only FP32"})
			return
		}
		n := 1
		for _, d := range t.Shape {
			n *= d
		}
		if n != len(t.Data) {
			writeJSON(w, 400, map[string]any{"error": "shape does not match data"})
			return
		}
		in[t.Name] = oip.Tensor{Name: t.Name, Shape: t.Shape, Data: t.Data}
	}
	outs, err := m.Infer(in)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	want := map[string]bool{}
	for _, o := range req.Outputs {
		want[o.Name] = true
	}
	var tail []byte
	var b strings.Builder
	b.WriteString(`{"model_name":"fake","outputs":[`)
	first := true
	for _, t := range outs {
		if len(want) > 0 && !want[t.Name] {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		name, _ := json.Marshal(t.Name)
		b.WriteString(`{"name":` + string(name) + `,"datatype":"FP32","shape":[`)
		for i, d := range t.Shape {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Itoa(d))
		}
		if req.Params.Binary {
			b.WriteString(`],"parameters":{"binary_data_size":` + strconv.Itoa(4*len(t.Data)) + `}}`)
			for _, v := range t.Data {
				tail = binary.LittleEndian.AppendUint32(tail, math.Float32bits(v))
			}
			continue
		}
		b.WriteString(`],"data":[`)
		buf := make([]byte, 0, 16)
		for i, v := range t.Data {
			if i > 0 {
				b.WriteByte(',')
			}
			buf = strconv.AppendFloat(buf[:0], float64(v), 'g', -1, 32)
			b.Write(buf)
		}
		b.WriteString(`]}`)
	}
	b.WriteString(`]}`)
	w.Header().Set("Content-Type", "application/json")
	if req.Params.Binary {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set(headerLength, strconv.Itoa(b.Len()))
	}
	_, _ = w.Write(append([]byte(b.String()), tail...))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
