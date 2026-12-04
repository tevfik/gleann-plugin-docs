package indra

import (
	"bytes"
	"context"
	"errors"
	"image"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// localStages makes the model read with in-process stand-ins for the local ONNX sessions, built from the same fake
// models the server serves, so that a page read by them must equal a page read by the server.
func localStages(t *testing.T, g *rig) {
	t.Helper()
	nc := len(trEnTokens) + 1
	det, rec, ord := detModel(), recModel(g.chars, nc, nil), orderModelWith(0, true, 0)
	g.m.detLocal = func(ink []float32, h, w int) ([]float32, int, int, int, error) {
		res, err := det.Infer(map[string]oip.Tensor{"x": {Shape: []int{1, 1, h, w}, Data: ink}})
		if err != nil {
			return nil, 0, 0, 0, err
		}
		return res[0].Data, res[0].Shape[1], res[0].Shape[2], res[0].Shape[3], nil
	}
	g.m.recLocal = func(crop []float32, height, w int) ([]float32, int, int, []int, error) {
		res, err := rec.Infer(map[string]oip.Tensor{"xs": {Shape: []int{1, 1, height, w}, Data: crop}})
		if err != nil {
			return nil, 0, 0, nil, err
		}
		keep, err := g.m.rem.classKeep(nc)
		return res[0].Data, res[0].Shape[1], res[0].Shape[2], keep, err
	}
	g.m.orderLocal = func(pg *Gray, lines []Line, feats []float32) ([]float32, []float32, []float32, error) {
		n := len(lines)
		res, err := ord.Infer(map[string]oip.Tensor{"xs": {Shape: []int{1, 1, n, ordRow},
			Data: packOrderRows(feats, lineThumbs(pg, lines, ordTH, ordTW), n)}})
		if err != nil {
			return nil, nil, nil, err
		}
		return res[0].Data, res[1].Data, res[2].Data, nil
	}
}

func logsTo(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &b
}

// With the server gone, every stage runs locally and the page reads as it did on the server; the outage is logged
// once per conversion, not once per page.
func TestOutageReadsPagesOnTheLocalStages(t *testing.T) {
	g := newRig(t, rigOpts{fallback: docparser.FallbackLocal})
	localStages(t, g)
	g.probe(t)
	p := &Parser{m: g.m, NoDeskew: true}
	ctx := context.Background()
	want, err := p.ParsePage(ctx, levelPage())
	if err != nil || !strings.Contains(want, "aaş") {
		t.Fatalf("on the server: %q, %v", want, err)
	}
	logs := logsTo(t)
	g.srv.Close() // down in the middle of the document
	for page := 2; page <= 4; page++ {
		got, err := p.ParsePage(ctx, levelPage())
		if err != nil || got != want {
			t.Fatalf("page %d: %q, %v; want %q", page, got, err, want)
		}
	}
	n := strings.Count(logs.String(), "[infer]")
	if n < 1 || n > 3 {
		t.Fatalf("%d fallback log lines for four pages, want one per stage (at most 3):\n%s", n, logs)
	}
	// Another conversation, same state: nothing more to say.
	if _, err := p.ParsePage(context.Background(), levelPage()); err != nil {
		t.Fatal(err)
	}
	if m := strings.Count(logs.String(), "[infer]"); m != n {
		t.Errorf("%d log lines after another conversation, want the same %d:\n%s", m, n, logs)
	}
}

// A page the server read in part before it went away is read whole by the local recogniser: no line twice, no mix.
func TestOutageMidPageRereadsEveryLineLocally(t *testing.T) {
	// One call in flight: the lines go one after the other, so the first is answered before the second finds the
	// model gone (with several in flight the failure could cancel the first before its answer arrives).
	g := newRig(t, rigOpts{fallback: docparser.FallbackLocal, inflight: 1})
	localStages(t, g)
	g.probe(t)
	onServer, err := (&Parser{m: g.m, NoDeskew: true}).ParsePage(context.Background(), levelPage())
	if err != nil || !strings.Contains(onServer, "aaş") {
		t.Fatalf("on the server: %q, %v", onServer, err)
	}
	lineCount := g.srv.Count(http.MethodPost, "/indra_rec/infer") // one call per line on the clean run
	if lineCount < 2 {
		t.Fatalf("the page has %d lines, the test needs two or more", lineCount)
	}
	// The local recogniser reads differently from the server: every line is blank (no confidence). A page that is
	// re-read whole therefore has no text; a page that kept the lines the server had answered would mix the two.
	var local atomic.Int32
	read := g.m.recLocal
	g.m.recLocal = func(crop []float32, height, w int) ([]float32, int, int, []int, error) {
		local.Add(1)
		data, steps, nc, keep, err := read(crop, height, w)
		blank := make([]float32, len(data))
		for st := 0; st < steps; st++ {
			blank[st*nc] = 10
		}
		return blank, steps, nc, keep, err
	}
	// The detector answers, then the server loses the recogniser from the second line on.
	var recCalls atomic.Int32
	g.srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/indra_rec/infer") && recCalls.Add(1) == 2 {
			g.srv.Unload("indra_rec")
		}
		return false
	}
	got, err := (&Parser{m: g.m, NoDeskew: true}).ParsePage(context.Background(), levelPage())
	if err != nil {
		t.Fatal(err)
	}
	if n := int(local.Load()); n != lineCount {
		t.Errorf("the local recogniser read %d lines, the page has %d", n, lineCount)
	}
	for _, text := range lineTexts[1:] {
		if strings.Contains(got, text) {
			t.Errorf("the page still has the server's reading %q of a line the local recogniser read:\n%s", text, got)
		}
	}
}

// With the mode error the same outage fails the page and no local stage runs.
func TestOutageInErrorModeFailsTheConversion(t *testing.T) {
	g := newRig(t, rigOpts{fallback: docparser.FallbackError})
	localStages(t, g)
	g.probe(t)
	g.srv.Close()
	_, err := (&Parser{m: g.m, NoDeskew: true}).ParsePage(context.Background(), levelPage())
	if !errors.Is(err, oip.ErrInferUnavailable) || strings.Contains(err.Error(), "fallback") {
		t.Fatalf("err = %v", err)
	}
}

// Without the local files the outage stays an outage and names the stage, the missing file and the remote error.
func TestOutageWithoutLocalFilesNamesTheMissingFile(t *testing.T) {
	for _, tc := range []struct {
		stages []string
		want   string // stage and file named
	}{
		{[]string{"indra_det"}, "det.onnx"},
		{[]string{"indra_rec"}, "rec.onnx"},
		{[]string{"indra_order"}, "order.onnx"},
	} {
		t.Run(tc.stages[0], func(t *testing.T) {
			g := newRig(t, rigOpts{fallback: docparser.FallbackLocal, stages: tc.stages})
			g.m.dir = t.TempDir() // no model files
			t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
			g.probe(t)
			g.srv.Close()
			p := &Parser{m: g.m, NoDeskew: true}
			if tc.stages[0] == "indra_det" {
				_, err := p.ParsePage(context.Background(), levelPage())
				checkMissing(t, err, "indra det")
				return
			}
			// The first stages run locally in this rig: give them stand-ins so the remote one is reached.
			g.m.detLocal = func(ink []float32, h, w int) ([]float32, int, int, int, error) {
				res, _ := detModel().Infer(map[string]oip.Tensor{"x": {Shape: []int{1, 1, h, w}, Data: ink}})
				return res[0].Data, res[0].Shape[1], res[0].Shape[2], res[0].Shape[3], nil
			}
			if tc.stages[0] == "indra_order" {
				g.m.recLocal = func(crop []float32, height, w int) ([]float32, int, int, []int, error) {
					res, _ := recModel(g.chars, len(trEnTokens)+1, nil).Infer(map[string]oip.Tensor{"xs": {Shape: []int{1, 1, height, w}, Data: crop}})
					keep, _ := g.m.rem.classKeep(len(trEnTokens) + 1)
					return res[0].Data, res[0].Shape[1], res[0].Shape[2], keep, nil
				}
			}
			_, err := p.ParsePage(context.Background(), levelPage())
			checkMissing(t, err, "indra "+strings.TrimPrefix(tc.stages[0], "indra_"))
		})
	}
}

func checkMissing(t *testing.T, err error, stage string) {
	t.Helper()
	if !errors.Is(err, oip.ErrInferUnavailable) || !errors.Is(err, os.ErrNotExist) && !strings.Contains(err.Error(), "onnx") {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{stage, "local fallback is not available", ".onnx", "connect: connection refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
}

// Another page-level error is not an outage: it is not sent to the local stages.
func TestBadResponseIsNotAnOutage(t *testing.T) {
	var bad atomic.Bool
	bad.Store(true)
	g := newRig(t, rigOpts{fallback: docparser.FallbackLocal,
		models: map[string]*oiptest.Model{"indra_rec": recModel(fakeVocab(), len(trEnTokens)+1, &bad)}})
	localStages(t, g)
	g.probe(t)
	_, err := (&Parser{m: g.m, NoDeskew: true}).ParsePage(context.Background(), levelPage())
	if !errors.Is(err, oip.ErrBadResponse) || strings.Contains(err.Error(), "fallback") {
		t.Fatalf("err = %v", err)
	}
}

func TestFallbackStatusAndSpecs(t *testing.T) {
	g := newRig(t, rigOpts{fallback: docparser.FallbackLocal, stages: []string{"indra_det", "indra_order"}})
	g.m.dir = t.TempDir()
	t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "none.so"))
	p := &Parser{m: g.m}
	st := p.Fallback()
	if st.Mode != "local" || st.Ready || strings.Join(st.Missing, ",") != "det.onnx,order.onnx,onnxruntime" {
		t.Errorf("status %+v", st)
	}
	if got := FallbackSpecs([]string{"indra_rec"}); len(got) != 1 || got[0].File != "rec.onnx" {
		t.Errorf("specs %v", got)
	}
	g.m.rem.r.Close()
}

// With the real 1.2.0 models in GLEANN_INDRA_MODELS, the stages of a parser whose server is down run on them and
// read the page as the all-local parser does. The test skips without the models and ONNX Runtime.
func TestOutageFallbackMatchesAllLocalRealModels(t *testing.T) {
	dir := os.Getenv(ModelDirEnv)
	if dir == "" || !Installed(dir) {
		t.Skipf("%s unset or the 1.2.0 models are not there", ModelDirEnv)
	}
	if _, err := docparser.FindORTLibrary(); err != nil {
		t.Skipf("ONNX Runtime not found: %v", err)
	}
	pg := textPage(1200, 600, 60, 120, []string{"Quarterly Inventory Report", "The warehouse received three shipments", "Deliveries were on time"})
	img := image.NewGray(image.Rect(0, 0, pg.W, pg.H))
	copy(img.Pix, pg.Pix)

	local, err := NewParser(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	want, err := local.ParsePage(context.Background(), img)
	if err != nil || !strings.Contains(want, "Quarterly") {
		t.Fatalf("all-local run: %q, %v", want, err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()
	ln.Close()
	s := &docparser.InferSettings{URL: url, Stages: docparser.IndraStages, Models: map[string]string{}, Timeout: 5 * time.Second,
		MaxInflight: 2, MaxResponseMB: 64, IndraOrderLines: docparser.DefaultIndraOrderLines, Fallback: docparser.FallbackLocal}
	p, err := NewParserWith(dir, 2, Options{Infer: s})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if st := p.Fallback(); !st.Ready {
		t.Fatalf("fallback status %+v", st)
	}
	got, err := p.ParsePage(context.Background(), img)
	if err != nil || got != want {
		t.Fatalf("with the server down: %q, %v; want %q", got, err, want)
	}
}

// The sessions an outage opened are closed after FallbackIdle without a page, and the next outage opens them again;
// the page that is running is never left without its sessions (the unload waits for the parser's lock).
func TestIdleFallbackSessionsAreUnloadedAndReopened(t *testing.T) {
	dir := os.Getenv(ModelDirEnv)
	if dir == "" || !Installed(dir) {
		t.Skipf("%s unset or the 1.2.0 models are not there", ModelDirEnv)
	}
	if _, err := docparser.FindORTLibrary(); err != nil {
		t.Skipf("ONNX Runtime not found: %v", err)
	}
	pg := textPage(1200, 600, 60, 120, []string{"Quarterly Inventory Report", "The warehouse received three shipments", "Deliveries were on time"})
	img := image.NewGray(image.Rect(0, 0, pg.W, pg.H))
	copy(img.Pix, pg.Pix)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()
	ln.Close()
	s := &docparser.InferSettings{URL: url, Stages: docparser.IndraStages, Models: map[string]string{}, Timeout: 5 * time.Second,
		MaxInflight: 2, MaxResponseMB: 64, IndraOrderLines: docparser.DefaultIndraOrderLines, Fallback: docparser.FallbackLocal,
		FallbackIdle: 300 * time.Millisecond}
	p, err := NewParserWith(dir, 2, Options{Infer: s})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	first, err := p.ParsePage(context.Background(), img)
	if err != nil || !strings.Contains(first, "Quarterly") {
		t.Fatalf("first page: %q, %v", first, err)
	}
	if !p.m.fallbackLoaded() {
		t.Fatal("the fallback sessions are not open after an outage")
	}
	deadline := time.Now().Add(10 * time.Second)
	for p.m.fallbackLoaded() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if p.m.fallbackLoaded() || p.m.det != nil || p.m.rec != nil || p.m.order != nil {
		t.Fatal("the idle fallback sessions were not unloaded")
	}
	again, err := p.ParsePage(context.Background(), img)
	if err != nil || again != first {
		t.Fatalf("after the unload: %q, %v; want %q", again, err, first)
	}
	if !p.m.fallbackLoaded() {
		t.Error("the next outage did not open the sessions again")
	}
}
