package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// closedAddr is the address of a port nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

// ppocrEngine starts the page parser with every stage on url, or none when url is "", and models as the PP-OCR
// model directory (the local fallback). fallback is the infer_fallback value.
func ppocrEngine(t *testing.T, url, fallback, models string) *EIFDoclingEngine {
	t.Helper()
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	t.Setenv(docparser.ModelDirEnv, models)
	t.Setenv(envOffline, "1")
	t.Setenv(envONNX, "")
	t.Setenv(envEngine, "")
	t.Setenv(envProfile, "")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "")
	for _, k := range []string{docparser.InferStagesEnv, docparser.InferAuthHeaderEnv, docparser.InferAllowPlainEnv,
		docparser.InferModelLayoutEnv, docparser.InferModelDetEnv, docparser.InferModelRecEnv, docparser.InferTimeoutEnv,
		docparser.InferMaxInflightEnv, docparser.InferMaxResponseEnv, docparser.InferTokenEnv, docparser.InferTokenFileEnv} {
		t.Setenv(k, "")
	}
	t.Setenv(docparser.InferURLEnv, url)
	t.Setenv(docparser.InferFallbackEnv, fallback)
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	t.Cleanup(func() { _ = eng.Close() })
	if eng.hybrid == nil {
		t.Fatal("the page parser did not start")
	}
	return eng
}

// dictOnly is a model directory that holds the character list and no model.
func dictOnly(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, docparser.LatinDict.File), []byte(oiptest.TestDictionary()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// realPPOCR returns the installed PP-OCR models, or skips.
func realPPOCR(t *testing.T) string {
	t.Helper()
	if _, err := docparser.FindORTLibrary(); err != nil {
		t.Skipf("onnxruntime not available: %v", err)
	}
	p, _ := docparser.ProfileByName("latin")
	for _, m := range docparser.DefaultModels(p) {
		if docparser.VerifyModel(docparser.ModelDir(), m) != nil {
			t.Skipf("model %s not installed in %s", m.File, docparser.ModelDir())
		}
	}
	return docparser.ModelDir()
}

func fixtureAbs(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(fixturePage)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &b
}

// Server down, local weights present: the page reads exactly as it does with every stage local.
func TestPPOCROutageReadsLocallyAsTheAllLocalRun(t *testing.T) {
	models := realPPOCR(t)
	local := ppocrEngine(t, "", "", models)
	want, _, err := local.Convert(context.Background(), fixtureAbs(t))
	if err != nil || !strings.Contains(want, "Quarterly Inventory Report") {
		t.Fatalf("all-local run: %q, %v", want, err)
	}
	eng := ppocrEngine(t, closedAddr(t), "local", models)
	got, pages, err := eng.Convert(context.Background(), fixtureAbs(t))
	if err != nil || pages != 1 || got != want {
		t.Fatalf("with the server down: %q, %d, %v\nwant %q", got, pages, err, want)
	}
	st := eng.InferenceStatus()
	if st["remote"] != "unreachable" || st["fallback"] != "local" || st["fallback_ready"] != true {
		t.Errorf("health = %v", st)
	}
}

func TestPPOCROutageInErrorModeFailsWith503(t *testing.T) {
	eng := ppocrEngine(t, closedAddr(t), "error", dictOnly(t))
	md, _, err := eng.Convert(context.Background(), fixtureAbs(t))
	if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
		t.Fatalf("md = %q, err = %v", md, err)
	}
	for _, want := range []string{"infer_fallback=error", "dial: connect: connection refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	st := eng.InferenceStatus()
	if st["remote"] != "unreachable" || st["fallback"] != "error" || st["ready"] != false {
		t.Errorf("health = %v", st)
	}
	if _, ok := st["fallback_ready"]; ok {
		t.Errorf("health reports a fallback readiness in the error mode: %v", st)
	}
}

func TestPPOCROutageWithoutLocalWeightsFailsWith503NamingTheFile(t *testing.T) {
	t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
	dir := dictOnly(t)
	eng := ppocrEngine(t, closedAddr(t), "", dir) // the default is local
	md, _, err := eng.Convert(context.Background(), fixtureAbs(t))
	if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
		t.Fatalf("md = %q, err = %v", md, err)
	}
	for _, want := range []string{filepath.Join(dir, "layout_publaynet.onnx"), "local fallback is not available", "dial: connect: connection refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	st := eng.InferenceStatus()
	if st["fallback"] != "local" || st["fallback_ready"] != false {
		t.Fatalf("health = %v", st)
	}
	if miss, _ := st["fallback_missing"].([]string); len(miss) != 4 {
		t.Errorf("fallback_missing = %v", st["fallback_missing"])
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), dir) {
		t.Errorf("health leaks the model directory: %s", raw)
	}
}

// The server is up for the first page of a scanned document and is gone for the rest: the later pages are read on
// this machine and the outage is logged once.
func TestPPOCRServerGoingDownMidDocument(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	models := realPPOCR(t)
	tools := t.TempDir()
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("pdftotext", `printf ' \f \f \f'`) // three scanned pages
	script("pdftoppm", `for last; do :; done; cp "`+fixtureAbs(t)+`" "${last}-1.png"`)
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "scans.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := oiptest.New(t, oiptest.Models())
	var layouts atomic.Int32
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		// The second page finds every model gone.
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "layout_publaynet/infer") && layouts.Add(1) == 2 {
			srv.Unload("layout_publaynet", "ppocrv5_mobile_det", "ppocrv5_latin_rec")
		}
		return false
	}
	eng := ppocrEngine(t, srv.URL, "local", models)
	logs := captureLogs(t)
	md, pages, err := eng.Convert(context.Background(), pdf)
	if err != nil || pages != 3 {
		t.Fatalf("md = %q, pages = %d, err = %v", md, pages, err)
	}
	// Page 1 was read by the fake server, whose canned boxes and text are not the fixture's (so it is some text of
	// its own, before the first local page); pages 2 and 3 were read by the local models and have the fixture's text.
	if first := strings.Index(md, "Quarterly Inventory Report"); first <= 0 || strings.TrimSpace(md[:first]) == "" {
		t.Errorf("page 1 (read by the server) is missing:\n%s", md)
	}
	if n := strings.Count(md, "Quarterly Inventory Report"); n != 2 {
		t.Errorf("%d pages read locally, want 2:\n%s", n, md)
	}
	onePerStage(t, logs.String())
	// The models were unloaded (the server stays up): the kind is model_missing, not unreachable.
	if st := eng.InferenceStatus(); st["remote"] != "model_missing" || st["status"] != "degraded" {
		t.Errorf("health = %v", st)
	}
}

// scannedPDF is a PDF of n pages with no text layer whose rendered pages are the fixture, with fake poppler tools.
func scannedPDF(t *testing.T, n int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	tools := t.TempDir()
	for name, body := range map[string]string{
		"pdftotext": `printf '` + strings.Repeat(" \\f", n) + `'`,
		"pdftoppm":  `for last; do :; done; cp "` + fixtureAbs(t) + `" "${last}-1.png"`,
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "scans.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return pdf
}

// Whatever the mode and the engine, an outage never gives a document whose scanned pages are empty.
func TestOutageNeverReturnsAnEmptyScannedDocument(t *testing.T) {
	pdf := scannedPDF(t, 2)
	t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
	for _, mode := range []string{"local", "error"} {
		for name, start := range map[string]func() *EIFDoclingEngine{
			"paddle": func() *EIFDoclingEngine { return ppocrEngine(t, closedAddr(t), mode, dictOnly(t)) },
			"indra":  func() *EIFDoclingEngine { e, _ := indraEngine(t, closedAddr(t), mode); return e },
		} {
			md, _, err := start().Convert(context.Background(), pdf)
			if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
				t.Errorf("%s, %s: md = %q, err = %v; want no document and ErrBackendUnavailable", name, mode, md, err)
			}
		}
	}
}

// indraEngine starts the Indra parser with its three stages on url and a model directory that holds the
// vocabulary file only (every stage is remote, so none of the weights is needed to start).
func indraEngine(t *testing.T, url, fallback string) (*EIFDoclingEngine, string) {
	t.Helper()
	dir := t.TempDir()
	meta := `{"det_long_side":640,"rec_height":32,"rec_window":3,"vocab":"{\"blank\":0,\"chars\":[\"a\",\"b\"]}"}`
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	t.Setenv("GLEANN_INDRA_MODELS", dir)
	t.Setenv(envOffline, "1")
	t.Setenv(envONNX, "")
	t.Setenv(envEngine, "indra")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "")
	for _, k := range []string{docparser.InferAuthHeaderEnv, docparser.InferAllowPlainEnv, docparser.InferTimeoutEnv,
		docparser.InferMaxInflightEnv, docparser.InferMaxResponseEnv, docparser.InferTokenEnv, docparser.InferTokenFileEnv} {
		t.Setenv(k, "")
	}
	t.Setenv(docparser.InferStagesEnv, "indra_det,indra_rec,indra_order")
	t.Setenv(docparser.InferURLEnv, url)
	t.Setenv(docparser.InferFallbackEnv, fallback)
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	t.Cleanup(func() { _ = eng.Close() })
	if eng.hybrid == nil {
		t.Fatal("the Indra parser did not start")
	}
	return eng, dir
}

// The same outage on the Indra engine: error mode fails with 503, local mode without weights names the file, and
// neither returns a document.
func TestIndraOutageErrorModeAndMissingWeights(t *testing.T) {
	t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
	eng, _ := indraEngine(t, closedAddr(t), "error")
	md, _, err := eng.Convert(context.Background(), fixtureAbs(t))
	if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" ||
		!strings.Contains(err.Error(), "infer_fallback=error") {
		t.Fatalf("error mode: md = %q, err = %v", md, err)
	}
	if st := eng.InferenceStatus(); st["remote"] != "unreachable" || st["fallback"] != "error" {
		t.Errorf("health = %v", st)
	}

	eng, dir := indraEngine(t, closedAddr(t), "local")
	md, _, err = eng.Convert(context.Background(), fixtureAbs(t))
	if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
		t.Fatalf("local mode: md = %q, err = %v", md, err)
	}
	for _, want := range []string{"indra det", filepath.Join(dir, "det.onnx"), "local fallback is not available", "dial: connect: connection refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	st := eng.InferenceStatus()
	miss, _ := st["fallback_missing"].([]string)
	if st["fallback"] != "local" || st["fallback_ready"] != false || len(miss) != 4 { // det, rec, order, onnxruntime
		t.Errorf("health = %v", st)
	}
}

// A legacy Office file converts twice (to OOXML, then again): the hint of error mode is added once.
func TestExplainOutageAddsTheHintOnce(t *testing.T) {
	eng := ppocrEngine(t, closedAddr(t), "error", dictOnly(t))
	err := oip.Unavailable("unreachable", "x")
	once := eng.explainOutage(err)
	twice := eng.explainOutage(once)
	if once.Error() != twice.Error() || strings.Count(twice.Error(), "infer_fallback=error") != 1 || !errors.Is(twice, oip.ErrInferUnavailable) {
		t.Errorf("once %q, twice %q", once, twice)
	}
	if plain := errors.New("not an outage"); eng.explainOutage(plain) != plain {
		t.Error("an error that is not an outage was changed")
	}
}

// While a remote stage runs on its local model /health says so, per stage with the kind, as degraded; once the remote
// is back it is plain again. (The presence check only stats files, so empty files stand in for the weights.)
func TestInferenceStatusNamesTheStagesOnTheirFallback(t *testing.T) {
	dir := dictOnly(t)
	p, _ := docparser.ProfileByName("latin")
	for _, m := range docparser.DefaultModels(p) {
		if _, err := os.Stat(filepath.Join(dir, m.File)); err != nil {
			if err := os.WriteFile(filepath.Join(dir, m.File), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	lib := filepath.Join(t.TempDir(), "libonnxruntime.so.1.99.0")
	if err := os.WriteFile(lib, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(docparser.LibEnv, lib)
	for _, fault := range []string{"unauthorized", "redirect", "model_missing", "model_mismatch"} {
		t.Run(fault, func(t *testing.T) {
			srv := oiptest.New(t, oiptest.Models())
			srv.SetFault(fault)
			eng := ppocrEngine(t, srv.URL, "local", dir)
			st := eng.InferenceStatus()
			if st["status"] != "degraded" || st["remote"] != fault || st["fallback_ready"] != true {
				t.Fatalf("status = %v", st)
			}
			states, _ := st["stage_state"].(map[string]any)
			if len(states) != 3 {
				t.Fatalf("stage_state = %v", states)
			}
			for stage, v := range states {
				if s, _ := v.(map[string]any); s["state"] != "fallback" || s["kind"] != fault {
					t.Errorf("stage %s = %v", stage, v)
				}
			}
			srv.SetFault("")
			if err := eng.remote().Probe(context.Background()); err != nil {
				t.Fatal(err)
			}
			if st := eng.InferenceStatus(); st["status"] != "ok" || st["remote"] != "ready" {
				t.Errorf("after the remote came back: %v", st)
			}
		})
	}
}

// In error mode every kind of outage is a 503 conversion error, the CPU is never used.
func TestErrorModeIsA503ForEveryKindOfOutage(t *testing.T) {
	for _, fault := range []string{"unauthorized", "redirect", "model_missing", "model_mismatch"} {
		t.Run(fault, func(t *testing.T) {
			srv := oiptest.New(t, oiptest.Models())
			srv.SetFault(fault)
			eng := ppocrEngine(t, srv.URL, "error", dictOnly(t))
			md, _, err := eng.Convert(context.Background(), fixtureAbs(t))
			if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" ||
				docparser.KindName(oip.Kind(err)) != fault || !strings.Contains(err.Error(), "infer_fallback=error") {
				t.Fatalf("md = %q, err = %v", md, err)
			}
		})
	}
}

// onePerStage checks the log of a conversion with an outage: each stage that ran locally said so exactly once
// (state changes only), however many pages it read.
func onePerStage(t *testing.T, logs string) {
	t.Helper()
	total := strings.Count(logs, "[infer]")
	if total < 1 || total > 3 {
		t.Errorf("%d fallback log lines, want one per stage (1 to 3):\n%s", total, logs)
	}
	for _, label := range []string{"layout", "text detection", "text recognition"} {
		if n := strings.Count(logs, "remote "+label+" is unavailable"); n > 1 {
			t.Errorf("%s is logged %d times, want once:\n%s", label, n, logs)
		}
	}
}
