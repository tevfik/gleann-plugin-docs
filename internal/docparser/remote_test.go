package docparser

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// remoteRig is an all-remote parser against the fake server.
type remoteRig struct {
	srv *oiptest.Server
	r   *Remote
	p   *Parser
	dir string
	now atomic.Int64 // injected clock, in seconds since an arbitrary start
}

func (g *remoteRig) clock() time.Time { return time.Unix(g.now.Load(), 0) }

// writeDict puts the stand-in character list where a local run keeps the real one.
func writeDict(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, LatinDict.File), []byte(oiptest.TestDictionary()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newRemoteRig(t *testing.T, models map[string]*oiptest.Model, mod func(*RemoteConfig)) *remoteRig {
	t.Helper()
	// The runtime library is never needed when every stage is remote.
	t.Setenv(LibEnv, filepath.Join(t.TempDir(), "no-such-libonnxruntime.so"))
	g := &remoteRig{dir: writeDict(t)}
	g.now.Store(1000)
	g.srv = oiptest.New(t, models)
	c, err := oip.New(oip.Options{BaseURL: g.srv.URL, Token: "tok-123", RetryBase: time.Microsecond,
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	cfg := RemoteConfig{Client: c, Layout: "layout_publaynet", Det: "ppocrv5_mobile_det", Rec: "ppocrv5_latin_rec", Now: g.clock}
	if mod != nil {
		mod(&cfg)
	}
	if g.r, err = NewRemote(cfg); err != nil {
		t.Fatal(err)
	}
	if g.p, err = New(Options{ModelDir: g.dir, Remote: g.r}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.p.Close() })
	return g
}

func whitePage(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	return img
}

func TestAllRemoteParsesAPageWithoutONNXRuntime(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	if err := g.r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	md, err := g.p.ParsePage(context.Background(), whitePage(320, 448))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md, oiptest.Text) {
		t.Fatalf("markdown = %q, want it to contain %q", md, oiptest.Text)
	}
	if g.srv.Count(http.MethodPost, "/ppocrv5_latin_rec/infer") == 0 || g.srv.Count(http.MethodPost, "/layout_publaynet/infer") != 1 ||
		g.srv.Count(http.MethodPost, "/ppocrv5_mobile_det/infer") != 1 {
		t.Errorf("requests: %+v", g.srv.Requests())
	}
	for _, rq := range g.srv.Requests() {
		if rq.Header.Get("Authorization") != "Bearer tok-123" {
			t.Errorf("%s %s without the credential", rq.Method, rq.Path)
		}
	}
	boxes, err := g.p.TableBoxes(context.Background(), whitePage(320, 448))
	if err != nil || len(boxes) != 0 {
		t.Errorf("TableBoxes = %v, %v", boxes, err)
	}
	st := g.r.Status()
	if !st.Ready || st.Stages[StageLayout] != "remote" || st.Reason != "" {
		t.Errorf("status = %+v", st)
	}
}

func TestParsePageStopsOnACancelledContext(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.p.ParsePage(ctx, whitePage(320, 448)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if g.srv.Infers() != 0 {
		t.Errorf("%d inference calls with a cancelled context", g.srv.Infers())
	}
}

func TestProbeValidatesMetadata(t *testing.T) {
	type mutate func(m map[string]*oiptest.Model)
	cases := map[string]struct {
		mut  mutate
		want []string // substrings of the error
	}{
		"rec classes differ from the dictionary": {func(m map[string]*oiptest.Model) {
			m["ppocrv5_latin_rec"].Outputs[0].Shape = []int64{-1, -1, 97}
		}, []string{`"ppocrv5_latin_rec"`, `"fetch_name_0"`, "[-1,-1,97]", "504 classes"}},
		"rec fixed width": {func(m map[string]*oiptest.Model) {
			m["ppocrv5_latin_rec"].Inputs[0].Shape = []int64{1, 3, 48, 320}
		}, []string{`"ppocrv5_latin_rec"`, "[1,3,48,320]", "fixed-shape"}},
		"det fixed size": {func(m map[string]*oiptest.Model) {
			m["ppocrv5_mobile_det"].Inputs[0].Shape = []int64{1, 3, 960, 960}
		}, []string{`"ppocrv5_mobile_det"`, "[1,3,960,960]", "fixed-shape"}},
		"det two inputs": {func(m map[string]*oiptest.Model) {
			md := m["ppocrv5_mobile_det"]
			md.Inputs = append(md.Inputs, md.Inputs[0])
		}, []string{`"ppocrv5_mobile_det"`, "2 inputs and 1 outputs"}},
		"datatype": {func(m map[string]*oiptest.Model) {
			m["ppocrv5_mobile_det"].Outputs[0].Datatype = "FP16"
		}, []string{`"fetch_name_0"`, "FP16", "FP32"}},
		"layout missing output": {func(m map[string]*oiptest.Model) {
			md := m["layout_publaynet"]
			md.Outputs = md.Outputs[1:]
		}, []string{`"layout_publaynet"`, `"transpose_0.tmp_0"`, "missing"}},
		"layout input name": {func(m map[string]*oiptest.Model) {
			m["layout_publaynet"].Inputs[0].Name = "images"
		}, []string{`"layout_publaynet"`, `"image"`}},
		"layout shape": {func(m map[string]*oiptest.Model) {
			m["layout_publaynet"].Inputs[0].Shape = []int64{1, 3, 640, 640}
		}, []string{`"image"`, "[1,3,640,640]", "[1,3,800,608]"}},
	}
	for name, c := range cases {
		models := oiptest.Models()
		c.mut(models)
		g := newRemoteRig(t, models, nil)
		err := g.r.Probe(context.Background())
		if !errors.Is(err, ErrInferUnavailable) || oip.Kind(err) != "model mismatch" {
			t.Errorf("%s: err = %v (kind %q)", name, err, oip.Kind(err))
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %q does not contain %q", name, err, w)
			}
		}
		if st := g.r.Status(); st.Ready || st.Reason != "model mismatch" {
			t.Errorf("%s: status %+v", name, st)
		}
		// A mismatch is fatal for pages too: no request reaches the model.
		if _, err := g.p.ParsePage(context.Background(), whitePage(320, 448)); !errors.Is(err, ErrInferUnavailable) {
			t.Errorf("%s: ParsePage err = %v", name, err)
		}
		if g.srv.Infers() != 0 {
			t.Errorf("%s: %d inference calls despite the mismatch", name, g.srv.Infers())
		}
	}
}

func TestReadinessAndOnDemandReprobe(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	g.srv.NotReady.Store(true)
	if st := g.r.Status(); st.Ready || st.Probed || st.Reason != "not probed yet" {
		t.Errorf("before any probe: %+v", st)
	}
	err := g.r.Probe(context.Background())
	if !errors.Is(err, ErrInferUnavailable) || oip.Kind(err) != "not ready" {
		t.Fatalf("not ready: %v", err)
	}
	if st := g.r.Status(); st.Ready || st.Reason != "not ready" || !st.Probed {
		t.Errorf("status = %+v", st)
	}
	ready := g.srv.Count(http.MethodGet, "/v2/health/ready")

	// Within 5 s a page fails at once, without touching the server.
	g.now.Add(2)
	if _, err := g.p.ParsePage(context.Background(), whitePage(320, 448)); !errors.Is(err, ErrInferUnavailable) {
		t.Fatalf("page while down: %v", err)
	}
	if n := g.srv.Count(http.MethodGet, "/v2/health/ready"); n != ready {
		t.Errorf("a page re-probed within 5 s (%d -> %d)", ready, n)
	}

	// The server comes back; after 5 s the next page probes and succeeds.
	g.srv.NotReady.Store(false)
	g.now.Add(10)
	md, err := g.p.ParsePage(context.Background(), whitePage(320, 448))
	if err != nil || !strings.Contains(md, oiptest.Text) {
		t.Fatalf("after recovery: %q, %v", md, err)
	}
	if st := g.r.Status(); !st.Ready {
		t.Errorf("status = %+v", st)
	}
}

// Callers that arrive together while the server is down share one probe
// instead of waiting for one each, and a caller that stops waiting leaves.
func TestConcurrentCallersShareOneProbe(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	g.srv.NotReady.Store(true)
	if err := g.r.Probe(context.Background()); err == nil {
		t.Fatal("expected the first probe to fail")
	}
	g.now.Add(10)
	before := g.srv.Count(http.MethodGet, "/v2/health/ready")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := g.r.gate(context.Background()); !errors.Is(err, ErrInferUnavailable) {
				t.Errorf("gate: %v", err)
			}
		}()
	}
	wg.Wait()
	if n := g.srv.Count(http.MethodGet, "/v2/health/ready") - before; n != 1 {
		t.Errorf("%d probes for 8 simultaneous callers, want 1", n)
	}

	g.r.pm <- struct{}{} // a probe is running
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.r.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Probe waiting for another probe with a cancelled context: %v", err)
	}
	<-g.r.pm
}

// A model removed from a server that stays up opens the circuit with its own
// reason, and the next probe after 5 s finds it again.
func TestModelRemovedFromARunningServerOpensTheCircuit(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	if err := g.r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.srv.Unload("ppocrv5_mobile_det")
	_, err := g.p.ParsePage(context.Background(), whitePage(320, 448))
	if !errors.Is(err, ErrInferUnavailable) || oip.Kind(err) != "model not found" {
		t.Fatalf("err = %v (kind %q)", err, oip.Kind(err))
	}
	if st := g.r.Status(); st.Ready || st.Reason != "model not found" {
		t.Errorf("status = %+v", st)
	}
	if strings.Contains(err.Error(), g.srv.URL) || strings.Contains(err.Error(), strings.TrimPrefix(g.srv.URL, "http://")) {
		t.Errorf("the error names the server: %v", err)
	}
	g.srv.Reload("ppocrv5_mobile_det")
	g.now.Add(10)
	if md, err := g.p.ParsePage(context.Background(), whitePage(320, 448)); err != nil || !strings.Contains(md, oiptest.Text) {
		t.Fatalf("after the model came back: %q, %v", md, err)
	}
}

func TestCircuitOpensAfterAnOutageAndFailsFast(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	if err := g.r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	var down atomic.Bool
	down.Store(true)
	g.srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if down.Load() && strings.HasSuffix(r.URL.Path, "/infer") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	_, err := g.p.ParsePage(context.Background(), whitePage(320, 448))
	if !errors.Is(err, ErrInferUnavailable) {
		t.Fatalf("err = %v", err)
	}
	calls := g.srv.Infers()
	if calls == 0 || calls > 6 { // layout and det, three attempts each at most
		t.Errorf("%d inference calls for the first page", calls)
	}
	if st := g.r.Status(); st.Ready {
		t.Error("still ready after an outage")
	}
	// The second page makes no inference request at all.
	if _, err := g.p.ParsePage(context.Background(), whitePage(320, 448)); !errors.Is(err, ErrInferUnavailable) {
		t.Fatal(err)
	}
	if n := g.srv.Infers(); n != calls {
		t.Errorf("the open circuit still sent %d requests", n-calls)
	}
}

func TestPerPageModelErrorsKeepTheServerReady(t *testing.T) {
	for name, mut := range map[string]func(m *oiptest.Model){
		"model error (400)": func(m *oiptest.Model) {
			m.Infer = func(map[string]oip.Tensor) ([]oip.Tensor, error) { return nil, errors.New("model blew up") }
		},
		"wrong map size": func(m *oiptest.Model) {
			m.Infer = func(map[string]oip.Tensor) ([]oip.Tensor, error) {
				return []oip.Tensor{{Name: oiptest.DetOut, Shape: []int{1, 1, 4, 4}, Data: make([]float32, 16)}}, nil
			}
		},
	} {
		models := oiptest.Models()
		mut(models["ppocrv5_mobile_det"])
		g := newRemoteRig(t, models, nil)
		if err := g.r.Probe(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, err := g.p.ParsePage(context.Background(), whitePage(320, 448))
		if err == nil || errors.Is(err, ErrInferUnavailable) {
			t.Errorf("%s: err = %v, want a per-page error", name, err)
		}
		if st := g.r.Status(); !st.Ready {
			t.Errorf("%s: one bad page opened the circuit: %+v", name, st)
		}
	}
}

func TestRecognitionStopsAtTheFirstError(t *testing.T) {
	var calls atomic.Int32
	models := oiptest.Models()
	models["ppocrv5_latin_rec"].Infer = func(map[string]oip.Tensor) ([]oip.Tensor, error) {
		calls.Add(1)
		return nil, errors.New("first line failed")
	}
	g := newRemoteRig(t, models, nil)
	if err := g.r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	img := whitePage(1000, 1000)
	var rects []image.Rectangle
	for i := 0; i < 20; i++ {
		rects = append(rects, image.Rect(50, 20+i*40, 900, 50+i*40))
	}
	_, err := g.p.ocr.recognizeAligned(context.Background(), img, rects, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "first line failed") || errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the first line's error", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d lines were sent after the first failed", n)
	}
}

func TestBackgroundProbeRecoversWithoutAPage(t *testing.T) {
	tick := make(chan time.Time)
	probed := make(chan error, 8)
	g := newRemoteRig(t, oiptest.Models(), func(c *RemoteConfig) {
		c.Tick = tick
		c.OnProbe = func(err error) { probed <- err }
	})
	g.srv.NotReady.Store(true)
	_ = g.r.Probe(context.Background())
	<-probed
	g.r.Start()
	tick <- time.Time{} // still down
	if err := <-probed; err == nil {
		t.Fatal("probe succeeded against a server that is not ready")
	}
	g.srv.NotReady.Store(false)
	tick <- time.Time{}
	if err := <-probed; err != nil {
		t.Fatalf("probe after recovery: %v", err)
	}
	if st := g.r.Status(); !st.Ready {
		t.Errorf("status = %+v", st)
	}
}

func TestStatusNeverHoldsTheAddressOrKey(t *testing.T) {
	g := newRemoteRig(t, oiptest.Models(), nil)
	g.srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(r.Header.Get("Authorization") + " " + r.Host))
		return true
	}
	_ = g.r.Probe(context.Background())
	st := g.r.Status()
	for _, s := range []string{st.Reason, st.Stages[StageDet]} {
		if strings.Contains(s, "tok-123") || strings.Contains(s, "127.0.0.1") {
			t.Errorf("status text %q leaks", s)
		}
	}
	if d := g.r.Detail(); strings.Contains(d, "tok-123") {
		t.Errorf("detail leaks the key: %q", d)
	}
}

func TestNewRemoteValidation(t *testing.T) {
	c, _ := oip.New(oip.Options{BaseURL: "http://127.0.0.1:1"})
	if _, err := NewRemote(RemoteConfig{Client: c}); err == nil {
		t.Error("no stage accepted")
	}
	if _, err := NewRemote(RemoteConfig{Client: c, Det: "bad name!"}); err == nil {
		t.Error("bad model name accepted")
	}
	r, err := NewRemote(RemoteConfig{Client: c, Det: "ppocrv5_mobile_det@2"})
	if err != nil || !r.Has(StageDet) || r.Has(StageRec) || r.AllRemote() || r.Model(StageDet) != "ppocrv5_mobile_det@2" {
		t.Errorf("%v %+v", err, r)
	}
	// A remote recogniser cannot serve the profile that keeps its list in the model.
	rec, _ := NewRemote(RemoteConfig{Client: c, Rec: "x"})
	if _, err := newOCR(t.TempDir(), ProfileChinese, 1, OCROptions{}, rec); err == nil || !strings.Contains(err.Error(), "remote") {
		t.Errorf("chinese + remote rec: %v", err)
	}
}

var _ = sync.Mutex{}
