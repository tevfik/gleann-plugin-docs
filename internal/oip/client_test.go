package oip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const secret = "s3cr3t-key-value"

// rig is a client against an httptest server whose waits are recorded, not slept.
type rig struct {
	c      *Client
	srv    *httptest.Server
	mu     sync.Mutex
	sleeps []time.Duration
}

func newRig(t *testing.T, h http.HandlerFunc, mod func(*Options)) *rig {
	t.Helper()
	r := &rig{}
	r.srv = httptest.NewServer(h)
	t.Cleanup(r.srv.Close)
	o := Options{BaseURL: r.srv.URL, Token: secret, Timeout: 30 * time.Second,
		Sleep: func(_ context.Context, d time.Duration) error {
			r.mu.Lock()
			r.sleeps = append(r.sleeps, d)
			r.mu.Unlock()
			return nil
		}}
	if mod != nil {
		mod(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	c.jitterFn = func(d time.Duration) time.Duration { return d }
	r.c = c
	return r
}

var (
	ref  = ModelRef{Name: "m"}
	one  = []Tensor{{Name: "x", Shape: []int{1, 2}, Data: []float32{1, 2}}}
	spec = []OutputSpec{{Name: "y", MaxElements: 4}}
)

func okBody(w http.ResponseWriter, name, dtype string, shape string, data string) {
	fmt.Fprintf(w, `{"outputs":[{"name":%q,"datatype":%q,"shape":%s,"data":%s}]}`, name, dtype, shape, data)
}

func TestInferRoundTripIsBitExact(t *testing.T) {
	vals := []float32{0, 1, -1, 0.1, 1.2345678e-10, math.MaxFloat32, math.SmallestNonzeroFloat32, 3.4028235e38, 16777217, 1e-45}
	var got []float32
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		var req struct {
			Inputs []struct {
				Name, Datatype string
				Shape          []int
				Data           []float32
			}
			Outputs []struct{ Name string }
		}
		if err := json.NewDecoder(q.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Inputs[0].Name != "x" || req.Inputs[0].Datatype != "FP32" || req.Outputs[0].Name != "y" {
			t.Errorf("request = %+v", req)
		}
		if q.URL.Path != "/v2/models/m/infer" || q.Header.Get("Content-Type") != "application/json" {
			t.Errorf("path %s, type %s", q.URL.Path, q.Header.Get("Content-Type"))
		}
		got = req.Inputs[0].Data
		// Echo as a nested array, in the server's own float formatting.
		var sb strings.Builder
		sb.WriteString("[[")
		for i, v := range req.Inputs[0].Data {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, "%v", v)
		}
		sb.WriteString("]]")
		okBody(w, "y", "FP32", fmt.Sprintf("[1,%d]", len(vals)), sb.String())
	}, nil)
	out, err := r.c.Infer(context.Background(), ref, []Tensor{{Name: "x", Shape: []int{1, len(vals)}, Data: vals}},
		[]OutputSpec{{Name: "y", MaxElements: len(vals)}})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range vals {
		if got[i] != v || out[0].Data[i] != v {
			t.Errorf("value %d: sent %v, server saw %v, got back %v", i, v, got[i], out[0].Data[i])
		}
	}
	if len(out[0].Shape) != 2 || out[0].Shape[1] != len(vals) {
		t.Errorf("shape = %v", out[0].Shape)
	}
}

func TestAuthHeaders(t *testing.T) {
	var seen http.Header
	h := func(w http.ResponseWriter, q *http.Request) {
		seen = q.Header.Clone()
		okBody(w, "y", "FP32", "[1]", "[1]")
	}
	r := newRig(t, h, nil)
	if _, err := r.c.Infer(context.Background(), ref, one, spec); err != nil {
		t.Fatal(err)
	}
	if seen.Get("Authorization") != "Bearer "+secret {
		t.Errorf("Authorization = %q", seen.Get("Authorization"))
	}
	r = newRig(t, h, func(o *Options) { o.AuthHeader = "X-Api-Key" })
	if _, err := r.c.Infer(context.Background(), ref, one, spec); err != nil {
		t.Fatal(err)
	}
	if seen.Get("X-Api-Key") != secret || seen.Get("Authorization") != "" {
		t.Errorf("custom header: %v", seen)
	}
	if seen.Get("Accept-Encoding") == "gzip" {
		t.Error("compression was requested")
	}
}

func TestTransportDisablesCompression(t *testing.T) {
	c, err := New(Options{BaseURL: "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.hc.Transport.(*http.Transport).DisableCompression {
		t.Error("DisableCompression is off")
	}
}

func TestRedirectIsNeverFollowed(t *testing.T) {
	var other atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		other.Add(1)
		okBody(w, "y", "FP32", "[1]", "[1]")
	}))
	defer target.Close()
	for _, code := range []int{301, 302, 307, 308} {
		r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
			http.Redirect(w, q, target.URL+q.URL.Path, code)
		}, func(o *Options) { o.AuthHeader = "X-Api-Key" })
		_, err := r.c.Infer(context.Background(), ref, one, spec)
		if !errors.Is(err, ErrInferUnavailable) || !strings.Contains(err.Error(), "redirect") {
			t.Fatalf("HTTP %d: err = %v", code, err)
		}
		if err := r.c.Ready(context.Background()); !errors.Is(err, ErrInferUnavailable) {
			t.Errorf("Ready after a redirect: %v", err)
		}
	}
	if n := other.Load(); n != 0 {
		t.Fatalf("the redirect target received %d requests", n)
	}
}

func TestResponseBoundComesFromTheRequest(t *testing.T) {
	// One output of at most 4 values allows 4*32 + 64 KiB. Send more.
	big := strings.Repeat(" ", 200<<10)
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		okBody(w, "y", "FP32", "[1]", "[1"+big+"]")
	}, nil)
	_, err := r.c.Infer(context.Background(), ref, one, spec)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v", err)
	}
	// The cap applies as well: a huge request bound is limited by MaxResponseBytes.
	r = newRig(t, func(w http.ResponseWriter, q *http.Request) {
		okBody(w, "y", "FP32", "[1]", "[1"+big+"]")
	}, func(o *Options) { o.MaxResponseBytes = 1000 })
	_, err = r.c.Infer(context.Background(), ref, one, []OutputSpec{{Name: "y", MaxElements: 1 << 30}})
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("cap: err = %v", err)
	}
}

func TestResponseValidation(t *testing.T) {
	cases := map[string]struct{ name, dtype, shape, data string }{
		"count differs from shape": {"y", "FP32", "[1,3]", "[1,2]"},
		"wrong datatype":           {"y", "FP16", "[1]", "[1]"},
		"missing output":           {"z", "FP32", "[1]", "[1]"},
		"shape over the bound":     {"y", "FP32", "[100]", "[1]"},
		"negative dim":             {"y", "FP32", "[-1]", "[1]"},
		"overflowing shape":        {"y", "FP32", "[4294967296,4294967296,4294967296]", "[1]"},
		"not a number":             {"y", "FP32", "[1]", `["a"]`},
	}
	for name, c := range cases {
		r := newRig(t, func(w http.ResponseWriter, q *http.Request) { okBody(w, c.name, c.dtype, c.shape, c.data) }, nil)
		_, err := r.c.Infer(context.Background(), ref, one, spec)
		if !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: err = %v", name, err)
		}
		if errors.Is(err, ErrInferUnavailable) {
			t.Errorf("%s: a bad response concerns one call, not the server", name)
		}
	}
}

func TestRetries(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		okBody(w, "y", "FP32", "[1]", "[1]")
	}, nil)
	if _, err := r.c.Infer(context.Background(), ref, one, spec); err != nil || calls.Load() != 2 {
		t.Fatalf("503 then 200: err %v, %d calls", err, calls.Load())
	}

	for _, code := range []int{400, 413, 422, 500} {
		calls.Store(0)
		r := newRig(t, func(w http.ResponseWriter, q *http.Request) { calls.Add(1); w.WriteHeader(code) }, nil)
		_, err := r.c.Infer(context.Background(), ref, one, spec)
		var se *StatusError
		if !errors.As(err, &se) || se.Code != code || calls.Load() != 1 {
			t.Errorf("HTTP %d: err %v after %d calls, want one call and a StatusError", code, err, calls.Load())
		}
		if errors.Is(err, ErrInferUnavailable) {
			t.Errorf("HTTP %d must not be 'unavailable'", code)
		}
	}
	for _, code := range []int{429, 502, 503, 504} {
		calls.Store(0)
		r := newRig(t, func(w http.ResponseWriter, q *http.Request) { calls.Add(1); w.WriteHeader(code) }, nil)
		_, err := r.c.Infer(context.Background(), ref, one, spec)
		if !errors.Is(err, ErrInferUnavailable) || calls.Load() != 3 {
			t.Errorf("HTTP %d: err %v after %d calls, want 3 attempts", code, err, calls.Load())
		}
		if len(r.sleeps) != 2 || r.sleeps[0] != 200*time.Millisecond || r.sleeps[1] != 800*time.Millisecond {
			t.Errorf("HTTP %d: backoff %v, want 200ms then 800ms", code, r.sleeps)
		}
	}
	for _, code := range []int{401, 403} {
		calls.Store(0)
		r := newRig(t, func(w http.ResponseWriter, q *http.Request) { calls.Add(1); w.WriteHeader(code) }, nil)
		_, err := r.c.Infer(context.Background(), ref, one, spec)
		if !errors.Is(err, ErrInferUnavailable) || calls.Load() != 1 {
			t.Errorf("HTTP %d: err %v after %d calls", code, err, calls.Load())
		}
	}
}

// A model that is gone (HTTP 404, or an error that says the model is not found,
// not ready or not loaded) is an outage; an ordinary model error is not.
func TestModelGoneOnInferIsUnavailable(t *testing.T) {
	cases := []struct {
		code int
		body string
		gone bool
	}{
		{404, `{"error":"model m not found"}`, true},
		{404, ``, true},
		{400, `{"error":"Model m is not ready"}`, true},
		{500, `{"error":"model 'm' not loaded"}`, true},
		{400, `{"error":"unexpected shape for input x"}`, false},
		{500, `{"error":"tensor not found in the graph"}`, false},
		{422, `{"error":"model m not found"}`, false},
	}
	for _, c := range cases {
		var calls atomic.Int32
		r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
			calls.Add(1)
			w.WriteHeader(c.code)
			fmt.Fprint(w, c.body)
		}, nil)
		_, err := r.c.Infer(context.Background(), ref, one, spec)
		if got := errors.Is(err, ErrInferUnavailable); got != c.gone {
			t.Errorf("HTTP %d %q: unavailable = %v, want %v (%v)", c.code, c.body, got, c.gone, err)
		}
		if c.gone && Kind(err) != "model not found" {
			t.Errorf("HTTP %d %q: kind %q", c.code, c.body, Kind(err))
		}
		if calls.Load() != 1 {
			t.Errorf("HTTP %d: %d calls, a missing model is not retried", c.code, calls.Load())
		}
	}
}

func TestRetryAfterIsHonouredUpToACeiling(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
		} else if calls.Load() == 2 {
			w.Header().Set("Retry-After", "3600")
		}
		if calls.Load() < 3 {
			w.WriteHeader(429)
			return
		}
		okBody(w, "y", "FP32", "[1]", "[1]")
	}, nil)
	if _, err := r.c.Infer(context.Background(), ref, one, spec); err != nil {
		t.Fatal(err)
	}
	if len(r.sleeps) != 2 || r.sleeps[0] != 2*time.Second || r.sleeps[1] != 5*time.Second {
		t.Errorf("waits = %v, want 2s then the 5s ceiling", r.sleeps)
	}
}

func TestNoRetryPastTheCallDeadline(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(503)
	}, nil)
	now := time.Now()
	r.c.now = func() time.Time { return now.Add(time.Hour) } // the wait would end after the deadline
	_, err := r.c.Infer(context.Background(), ref, one, spec)
	if !errors.Is(err, ErrInferUnavailable) || calls.Load() != 1 || len(r.sleeps) != 0 {
		t.Fatalf("err %v, %d calls, waits %v", err, calls.Load(), r.sleeps)
	}
}

func TestDialErrorsAreRetriedAndNothingElse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens: connection refused
	r := newRig(t, func(http.ResponseWriter, *http.Request) {}, func(o *Options) { o.BaseURL = "http://" + addr })
	_, err = r.c.Infer(context.Background(), ref, one, spec)
	if !errors.Is(err, ErrInferUnavailable) || len(r.sleeps) != 2 {
		t.Fatalf("refused: err %v, waits %v (want 2 retries)", err, r.sleeps)
	}
	if strings.Contains(err.Error(), "http://") || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), addr) {
		t.Errorf("error carries the address or key: %v", err)
	}
	if n := strings.Count(err.Error(), "unavailable"); n != 1 {
		t.Errorf("the prefix appears %d times in %q", n, err)
	}
	if d := Detail(err); strings.Contains(d, "unavailable") || !strings.Contains(d, "connection refused") {
		t.Errorf("Detail = %q", d)
	}

	// A connection cut after the request was sent is not retried.
	var calls atomic.Int32
	r = newRig(t, func(w http.ResponseWriter, q *http.Request) {
		calls.Add(1)
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	}, nil)
	_, err = r.c.Infer(context.Background(), ref, one, spec)
	if !errors.Is(err, ErrInferUnavailable) || calls.Load() != 1 || len(r.sleeps) != 0 {
		t.Fatalf("cut: err %v, %d calls, waits %v", err, calls.Load(), r.sleeps)
	}
}

func TestCancellationReturnsTheContextError(t *testing.T) {
	started := make(chan struct{})
	sawCancel := make(chan struct{})
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body) // lets the server notice a dropped connection
		close(started)
		<-q.Context().Done() // blocks until the client goes away
		close(sawCancel)
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := r.c.Infer(ctx, ref, one, spec); errc <- err }()
	<-started
	cancel()
	err := <-errc
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrInferUnavailable) {
		t.Fatalf("err = %v, want the bare context error", err)
	}
	<-sawCancel // the server handler saw the cancelled context
}

func TestPerCallTimeoutIsUnavailableNotACancel(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) { _, _ = io.Copy(io.Discard, q.Body); <-q.Context().Done() },
		func(o *Options) { o.Timeout = 20 * time.Millisecond })
	_, err := r.c.Infer(context.Background(), ref, one, spec)
	if !errors.Is(err, ErrInferUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestInflightLimitAndAcquireHonoursContext(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{}, 4)
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		entered <- struct{}{}
		<-hold
		okBody(w, "y", "FP32", "[1]", "[1]")
	}, func(o *Options) { o.MaxInflight = 1 })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = r.c.Infer(context.Background(), ref, one, spec) }()
	<-entered // the single slot is taken
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.c.Infer(ctx, ref, one, spec); !errors.Is(err, context.Canceled) {
		t.Errorf("waiting for a slot with a cancelled context: %v", err)
	}
	close(hold)
	wg.Wait()
	if len(entered) != 0 {
		t.Error("a second call reached the server while the slot was taken")
	}
}

func TestTheKeyNeverAppearsInErrors(t *testing.T) {
	// A server that echoes the credential header back in its error body.
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error":"bad header %s\n\x00 %s"}`, q.Header.Get("Authorization"), strings.Repeat("x", 1000))
	}, nil)
	_, err := r.c.Infer(context.Background(), ref, one, spec)
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatal(err)
	}
	if strings.Contains(err.Error(), secret) || strings.ContainsAny(err.Error(), "\n\x00") || len(se.Msg) > errMsgMax+3 {
		t.Errorf("unsafe error text (%d bytes): %q", len(se.Msg), err.Error())
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Errorf("the echoed key was not redacted: %q", err.Error())
	}
}

func TestProbes(t *testing.T) {
	ready := atomic.Bool{}
	ready.Store(true)
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		switch q.URL.Path {
		case "/v2/health/ready":
			if !ready.Load() {
				w.WriteHeader(503)
			}
		case "/v2/models/m/ready":
			w.WriteHeader(404) // an older server without it: tolerated
		case "/v2/models/m":
			fmt.Fprint(w, `{"name":"m","inputs":[{"name":"x","datatype":"FP32","shape":[-1,3]}],"outputs":[{"name":"y","datatype":"FP32","shape":[-1]}]}`)
		case "/v2/models/n/versions/2":
			w.WriteHeader(404)
		}
	}, nil)
	ctx := context.Background()
	if err := r.c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.c.ModelReady(ctx, ref); err != nil {
		t.Errorf("a 404 on the model ready endpoint must be tolerated: %v", err)
	}
	md, err := r.c.ModelMetadata(ctx, ref)
	if err != nil || md.Inputs[0].Name != "x" || md.Inputs[0].Shape[0] != -1 || md.Outputs[0].Name != "y" {
		t.Fatalf("metadata %+v, %v", md, err)
	}
	if _, err := r.c.ModelMetadata(ctx, ModelRef{Name: "n", Version: "2"}); !errors.Is(err, ErrInferUnavailable) {
		t.Errorf("a missing model: %v", err)
	}
	ready.Store(false)
	if err := r.c.Ready(ctx); !errors.Is(err, ErrInferUnavailable) || len(r.sleeps) != 0 {
		t.Errorf("not ready: %v (probes do not retry; waits %v)", err, r.sleeps)
	}
}

func TestOptionsValidation(t *testing.T) {
	bad := map[string]Options{
		"userinfo":       {BaseURL: "https://u:p@host"},
		"query":          {BaseURL: "https://host/?a=b"},
		"fragment":       {BaseURL: "https://host/#x"},
		"scheme":         {BaseURL: "ftp://host"},
		"no host":        {BaseURL: "https://"},
		"empty":          {BaseURL: ""},
		"plaintext+key":  {BaseURL: "http://gpu.example:8000", Token: "k"},
		"header host":    {BaseURL: "https://h", AuthHeader: "Host"},
		"header content": {BaseURL: "https://h", AuthHeader: "Content-Type"},
		"header inf":     {BaseURL: "https://h", AuthHeader: "Inference-Header-Content-Length"},
		"header space":   {BaseURL: "https://h", AuthHeader: "X Key"},
		"newline key":    {BaseURL: "https://h", Token: "a\nb"},
	}
	for name, o := range bad {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	good := map[string]Options{
		"https":          {BaseURL: "https://gw.example/inference", Token: "k"},
		"loopback http":  {BaseURL: "http://127.0.0.1:8000", Token: "k"},
		"localhost http": {BaseURL: "http://localhost:8000", Token: "k"},
		"v6 loopback":    {BaseURL: "http://[::1]:8000", Token: "k"},
		"plain no key":   {BaseURL: "http://gpu.example:8000"},
		"plain allowed":  {BaseURL: "http://gpu.example:8000", Token: "k", AllowPlaintext: true},
		"custom header":  {BaseURL: "https://h", Token: "k", AuthHeader: "X-Api-Key"},
	}
	for name, o := range good {
		if _, err := New(o); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPathPrefixAndVersion(t *testing.T) {
	var path string
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) { path = q.URL.Path; okBody(w, "y", "FP32", "[1]", "[1]") },
		func(o *Options) { o.BaseURL += "/inference/" })
	m, err := ParseModelRef("layout_publaynet@3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.Infer(context.Background(), m, one, spec); err != nil {
		t.Fatal(err)
	}
	if path != "/inference/v2/models/layout_publaynet/versions/3/infer" {
		t.Errorf("path = %s", path)
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a b", "a@x", "a@", "-a", "a@1@2"} {
		if _, err := ParseModelRef(bad); err == nil {
			t.Errorf("model name %q accepted", bad)
		}
	}
}

func TestNormalizeAndSameServer(t *testing.T) {
	same := [][2]string{
		{"https://Gpu.Example:443/", "https://gpu.example"},
		{"http://gpu.example:80", " http://GPU.example/ "},
		{"https://gw.example/inference/", "https://gw.example/inference"},
		{"", ""},
	}
	for _, p := range same {
		if !SameServer(p[0], p[1]) {
			t.Errorf("%q and %q should be the same server", p[0], p[1])
		}
	}
	different := [][2]string{
		{"http://gpu.example", "https://gpu.example"},
		{"https://gpu.example", "https://gpu.example:8443"},
		{"https://gpu.example/a", "https://gpu.example/b"},
		{"https://gpu.example", "https://gpu2.example"},
		{"https://gpu.example", ""},
		{"", "https://gpu.example"},
		{"https://gpu.example", "https://u:p@gpu.example"}, // invalid: treated as a move
		{"not a url", "not a url?"},
	}
	for _, p := range different {
		if SameServer(p[0], p[1]) {
			t.Errorf("%q and %q must not count as the same server", p[0], p[1])
		}
	}
}

func TestEncodeRejectsInconsistentInput(t *testing.T) {
	if _, err := encodeRequest([]Tensor{{Name: "x", Shape: []int{2, 2}, Data: []float32{1}}}, nil); err == nil {
		t.Error("shape/data mismatch accepted")
	}
	if _, err := encodeRequest([]Tensor{{Name: "x", Shape: []int{1}, Data: []float32{float32(math.NaN())}}}, nil); err == nil {
		t.Error("NaN accepted")
	}
	if _, err := encodeRequest([]Tensor{{Name: "x", Shape: []int{-1}, Data: nil}}, nil); err == nil {
		t.Error("negative dimension accepted")
	}
}
