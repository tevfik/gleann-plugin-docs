package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	for _, k := range []string{docparser.InferStagesEnv, docparser.InferAuthHeaderEnv, docparser.InferAllowPlainEnv, docparser.InferBinaryEnv,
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
	script("pdftoppm", `for last; do :; done; cp "`+fixtureAbs(t)+`" "${last}-1.tif"`)
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "scans.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// What the fake server reads on the fixture, for page 1 (a server that stays up: its own reading of the page).
	serverRead, _, err := ppocrEngine(t, oiptest.New(t, oiptest.Models()).URL, "local", models).Convert(context.Background(), fixtureAbs(t))
	if err != nil || strings.TrimSpace(serverRead) == "" || strings.Contains(serverRead, "Quarterly Inventory Report") {
		t.Fatalf("the reference reading of the server: %q, %v", serverRead, err)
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
	// Page 1 was read by the fake server: the document starts with its reading, not with a local page. (The local
	// reading starts with a heading, so a lost page 1 would leave just "## " before it.)
	if !strings.HasPrefix(strings.TrimSpace(md), strings.TrimSpace(serverRead)) {
		t.Errorf("page 1 is missing or differs from the server's reading %q:\n%s", serverRead, md)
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
		"pdftoppm":  `for last; do :; done; cp "` + fixtureAbs(t) + `" "${last}-1.tif"`,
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
	for _, k := range []string{docparser.InferAuthHeaderEnv, docparser.InferAllowPlainEnv, docparser.InferBinaryEnv, docparser.InferTimeoutEnv,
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

// An invalid infer_fallback value used to turn the page parser off, and a PDF with digital and scanned pages then came
// back without its scanned page. It now means the default: the page is read (here by the server) and the setting shown
// is the effective one.
func TestInvalidFallbackValueDoesNotDropScannedPages(t *testing.T) {
	pdf := layeredPDF(t, digitalText, "")
	srv := oiptest.New(t, oiptest.Models())
	logs := captureLogs(t)
	eng := ppocrEngine(t, srv.URL, "bogus", dictOnly(t))
	md, pages, err := eng.Convert(context.Background(), pdf)
	if err != nil || pages != 2 || !strings.Contains(md, "real text layer") {
		t.Fatalf("md = %q, pages = %d, err = %v", md, pages, err)
	}
	// The scanned page is there: the text after the digital page is what the server read.
	if rest := strings.TrimSpace(strings.TrimPrefix(md, strings.TrimSpace(promoteNumberedHeadings(digitalText)))); rest == "" {
		t.Errorf("the scanned page is missing:\n%s", md)
	}
	if n := strings.Count(logs.String(), `"bogus" is not valid`); n != 1 || strings.Contains(logs.String(), "page parser is off") {
		t.Errorf("log:\n%s", logs)
	}
	if st := eng.InferenceStatus(); st["fallback"] != "local" || st["remote"] != "ready" {
		t.Errorf("health = %v", st)
	}
	// With the server gone and no local models, the scanned page is a 503, not a skipped page.
	eng = ppocrEngine(t, closedAddr(t), "bogus", dictOnly(t))
	if md, _, err := eng.Convert(context.Background(), pdf); !errors.Is(err, ErrBackendUnavailable) || md != "" {
		t.Errorf("md = %q, err = %v; want a 503", md, err)
	}
}

// After an outage the first conversion that finds the server back uses it for every stage, and /health says so only
// then: it never reads "remote" for a stage the next page would still run locally.
func TestFirstConversionAfterRecoveryRunsEveryStageRemotely(t *testing.T) {
	models := realPPOCR(t)
	srv := oiptest.New(t, oiptest.Models())
	eng := ppocrEngine(t, srv.URL, "local", models)
	logs := captureLogs(t)
	infers := func() [3]int {
		return [3]int{srv.Count(http.MethodPost, "layout_publaynet/infer"), srv.Count(http.MethodPost, "ppocrv5_mobile_det/infer"),
			srv.Count(http.MethodPost, "ppocrv5_latin_rec/infer")}
	}
	remote := func(st map[string]any) bool {
		for _, v := range st["stage_state"].(map[string]any) {
			if s, _ := v.(map[string]any); s["state"] != "remote" {
				return false
			}
		}
		return st["status"] == "ok"
	}

	srv.SetFault("unauthorized")
	local, _, err := eng.Convert(context.Background(), fixtureAbs(t))
	if err != nil || !strings.Contains(local, "Quarterly Inventory Report") {
		t.Fatalf("on the local models: %q, %v", local, err)
	}
	if remote(eng.InferenceStatus()) {
		t.Fatalf("health claims the remote during the outage: %v", eng.InferenceStatus())
	}

	srv.SetFault("")
	if remote(eng.InferenceStatus()) { // nobody has probed yet: not the remote's state to claim
		t.Errorf("health claims the remote before the server was probed: %v", eng.InferenceStatus())
	}
	before := infers()
	if _, _, err := eng.Convert(context.Background(), fixtureAbs(t)); err != nil {
		t.Fatal(err)
	}
	after := infers()
	for i, name := range []string{"layout", "det", "rec"} {
		if after[i] == before[i] {
			t.Errorf("%s did not run on the server in the first conversion after recovery", name)
		}
	}
	if st := eng.InferenceStatus(); !remote(st) {
		t.Errorf("health after the conversion: %v", st)
	}
	for _, label := range []string{"layout", "text detection", "text recognition"} {
		if n := strings.Count(logs.String(), "remote "+label+" is back"); n != 1 {
			t.Errorf("%s is back: %d lines, want 1:\n%s", label, n, logs)
		}
	}
}

// An overloaded server answers the readiness checks and refuses every /infer call: a passed probe closes the circuit
// but every page still runs locally, and /health says so per stage until a call of that stage succeeds remotely.
func TestHealthFollowsWhatTheStagesDidNotTheCircuit(t *testing.T) {
	models := realPPOCR(t)
	srv := oiptest.New(t, oiptest.Models())
	var busy atomic.Bool
	busy.Store(true)
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if busy.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/infer") {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	eng := ppocrEngine(t, srv.URL, "local", models)
	states := func(st map[string]any) (map[string]string, string) {
		out := map[string]string{}
		for k, v := range st["stage_state"].(map[string]any) {
			s, _ := v.(map[string]any)
			out[k] = fmt.Sprint(s["state"], "/", s["kind"])
		}
		return out, fmt.Sprint(st["status"])
	}

	got, _, err := eng.Convert(context.Background(), fixtureAbs(t))
	if err != nil || !strings.Contains(got, "Quarterly Inventory Report") {
		t.Fatalf("on the local models: %q, %v", got, err)
	}
	// The background prober, or the next page's gate, finds the readiness checks passing and closes the circuit.
	if err := eng.remote().Probe(context.Background()); err != nil {
		t.Fatalf("the readiness probe of an overloaded server: %v", err)
	}
	if ss := eng.remote().Status(); !ss.Ready {
		t.Fatalf("circuit still open: %+v", ss)
	}
	st := eng.InferenceStatus()
	per, status := states(st)
	if status != "degraded" || len(per) == 0 {
		t.Fatalf("health after a conversion on the local models: %v", st)
	}
	for stage, s := range per {
		if !strings.HasPrefix(s, "fallback/") {
			t.Errorf("stage %s reads %q, want fallback with a kind: %v", stage, s, st)
		}
	}

	busy.Store(false)
	if _, _, err := eng.Convert(context.Background(), fixtureAbs(t)); err != nil {
		t.Fatal(err)
	}
	st = eng.InferenceStatus()
	per, status = states(st)
	for stage, s := range per {
		if !strings.HasPrefix(s, "remote/") {
			t.Errorf("stage %s reads %q after a call went through: %v", stage, s, st)
		}
	}
	if status != "ok" || st["remote"] != "ready" {
		t.Errorf("health after recovery: %v", st)
	}
}

// An outage a probe can see ends when a probe passes: an idle plugin reads ok again without a conversion. A refusal of
// the inference call itself (not_ready) is not something a ready check can rule out, so it stays until a call of the
// stage succeeds.
func TestHealthClearsProbeVisibleOutagesWhenAProbePasses(t *testing.T) {
	models := realPPOCR(t)
	srv := oiptest.New(t, oiptest.Models())
	eng := ppocrEngine(t, srv.URL, "local", models)
	srv.SetFault("unauthorized")
	if _, _, err := eng.Convert(context.Background(), fixtureAbs(t)); err != nil {
		t.Fatal(err)
	}
	if st := eng.InferenceStatus(); st["status"] != "degraded" || st["remote"] != "unauthorized" {
		t.Fatalf("during the outage: %v", st)
	}
	srv.SetFault("")
	if err := eng.remote().Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := eng.InferenceStatus()
	if st["status"] != "ok" || st["remote"] != "ready" {
		t.Errorf("server fixed and probe passed, no conversion: %v", st)
	}
	for stage, v := range st["stage_state"].(map[string]any) {
		if s, _ := v.(map[string]any); s["state"] != "remote" {
			t.Errorf("stage %s reads %v", stage, v)
		}
	}
}

func TestHealthKeepsNotReadyAfterAPassedProbe(t *testing.T) {
	for _, mode := range []string{"local", "error"} {
		t.Run(mode, func(t *testing.T) {
			models := realPPOCR(t)
			srv := oiptest.New(t, oiptest.Models())
			var busy atomic.Bool
			busy.Store(true)
			srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if busy.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/infer") {
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return true
				}
				return false
			}
			eng := ppocrEngine(t, srv.URL, mode, models)
			_, _, err := eng.Convert(context.Background(), fixtureAbs(t))
			if mode == "error" && !errors.Is(err, oip.ErrInferUnavailable) {
				t.Fatalf("error mode: %v", err)
			}
			if err := eng.remote().Probe(context.Background()); err != nil {
				t.Fatal(err)
			}
			st := eng.InferenceStatus()
			want := map[string]string{"local": "fallback", "error": "unavailable"}[mode]
			if st["status"] != "degraded" {
				t.Errorf("health after a passed probe on an overloaded server: %v", st)
			}
			seen := 0
			for stage, v := range st["stage_state"].(map[string]any) {
				s, _ := v.(map[string]any)
				if s["state"] == want && s["kind"] == "not_ready" {
					seen++
				} else if mode == "local" {
					t.Errorf("stage %s reads %v, want %s/not_ready", stage, v, want)
				}
			}
			if seen == 0 {
				t.Errorf("no stage reads %s/not_ready: %v", want, st)
			}
			busy.Store(false)
			if _, _, err := eng.Convert(context.Background(), fixtureAbs(t)); err != nil {
				t.Fatal(err)
			}
			if st := eng.InferenceStatus(); st["status"] != "ok" {
				t.Errorf("after a call went through: %v", st)
			}
		})
	}
}
