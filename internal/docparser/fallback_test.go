package docparser

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// closedURL is the address of a port nothing listens on.
func closedURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

func fastClient(t *testing.T, url string) *oip.Client {
	t.Helper()
	c, err := oip.New(oip.Options{BaseURL: url, RetryBase: time.Microsecond,
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fbParser is a parser whose three stages run on url, with the models of dir as the local fallback.
func fbParser(t *testing.T, url, dir, mode string) *Parser {
	t.Helper()
	r, err := NewRemote(RemoteConfig{Client: fastClient(t, url), Layout: "layout_publaynet", Det: "ppocrv5_mobile_det",
		Rec: "ppocrv5_latin_rec", Fallback: mode})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(Options{ModelDir: dir, Remote: r})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// realModelDir is the directory of the installed PP-OCR models, or a skip.
func realModelDir(t *testing.T) string {
	t.Helper()
	if _, err := FindORTLibrary(); err != nil {
		t.Skipf("onnxruntime not available: %v", err)
	}
	p, _ := ProfileByName("latin")
	for _, m := range DefaultModels(p) {
		if VerifyModel(ModelDir(), m) != nil {
			t.Skipf("model %s not installed in %s", m.File, ModelDir())
		}
	}
	return ModelDir()
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &b
}

func TestParseFallback(t *testing.T) {
	for in, want := range map[string]string{"": "local", "local": "local", " LOCAL ": "local", "error": "error", "Error": "error"} {
		if got, err := ParseFallback(in); err != nil || got != want {
			t.Errorf("ParseFallback(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseFallback("remote"); err == nil {
		t.Error("an unknown mode was accepted")
	}
	s, err := InferSettingsFromEnv(func(k string) string {
		return map[string]string{InferURLEnv: "http://127.0.0.1:1", InferFallbackEnv: "error"}[k]
	})
	if err != nil || s.Fallback != FallbackError {
		t.Fatalf("settings: %+v, %v", s, err)
	}
	if s, _ = InferSettingsFromEnv(func(k string) string { return map[string]string{InferURLEnv: "http://127.0.0.1:1"}[k] }); s.Fallback != FallbackLocal {
		t.Errorf("default = %q, want local", s.Fallback)
	}
	// A bad value is not an error (it would switch the page parser off): it warns once and means local.
	resetBadSettingWarnings()
	logs := captureLog(t)
	for i := 0; i < 2; i++ {
		s, err := InferSettingsFromEnv(func(k string) string {
			return map[string]string{InferURLEnv: "http://127.0.0.1:1", InferFallbackEnv: "never"}[k]
		})
		if err != nil || s.Fallback != FallbackLocal {
			t.Errorf("a bad value: %+v, %v", s, err)
		}
	}
	if n := strings.Count(logs.String(), `"never" is not valid`); n != 1 || !strings.Contains(logs.String(), "want local or error") {
		t.Errorf("the warning is logged %d times:\n%s", n, logs)
	}
}

// With the mode error, an outage fails the page as an outage and no local model is looked for.
func TestOutageInErrorModeFailsWithoutLocalModels(t *testing.T) {
	dir := writeDict(t)
	p := fbParser(t, closedURL(t), dir, FallbackError)
	_, err := p.ParsePage(context.Background(), whitePage(320, 448))
	if !errors.Is(err, ErrInferUnavailable) || oip.Kind(err) != "unreachable" {
		t.Fatalf("err = %v (kind %q)", err, oip.Kind(err))
	}
	if strings.Contains(err.Error(), "fallback") {
		t.Errorf("error mode mentions a fallback: %v", err)
	}
	if st := p.Fallback(); st.Mode != FallbackError || st.Ready || len(st.Missing) != 0 {
		t.Errorf("fallback status %+v", st)
	}
}

// With the mode local and no local weights the outage stays a 503 and names the stage, the missing file and the
// remote error.
func TestOutageWithoutLocalWeightsNamesTheMissingFile(t *testing.T) {
	dir := writeDict(t) // the character list only: no .onnx file
	t.Setenv(LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
	p := fbParser(t, closedURL(t), dir, FallbackLocal)
	_, err := p.ParsePage(context.Background(), whitePage(320, 448))
	if !errors.Is(err, ErrInferUnavailable) || !errors.Is(err, ErrModelMissing) {
		t.Fatalf("err = %v, want an outage that is also ErrModelMissing", err)
	}
	for _, want := range []string{"local fallback is not available", ".onnx", "dial: connect: connection refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	if !strings.Contains(err.Error(), "layout") && !strings.Contains(err.Error(), "text detection") {
		t.Errorf("%q names no stage", err)
	}
	st := p.Fallback()
	if st.Mode != FallbackLocal || st.Ready || len(st.Missing) != 4 { // layout, det, rec and onnxruntime
		t.Errorf("fallback status %+v", st)
	}
}

// A malformed answer is not an outage: it is not sent to the local model.
func TestBadResponseDoesNotFallBack(t *testing.T) {
	models := oiptest.Models()
	models["ppocrv5_mobile_det"].Infer = func(m map[string]oip.Tensor) ([]oip.Tensor, error) {
		return []oip.Tensor{{Name: oiptest.DetOut, Shape: []int{1, 1, 2, 2}, Data: make([]float32, 4)}}, nil
	}
	srv := oiptest.New(t, models)
	dir := writeDict(t)
	t.Setenv(LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
	p := fbParser(t, srv.URL, dir, FallbackLocal)
	_, err := p.ParsePage(context.Background(), whitePage(320, 448))
	if !errors.Is(err, oip.ErrBadResponse) || errors.Is(err, ErrInferUnavailable) || strings.Contains(err.Error(), "fallback") {
		t.Fatalf("err = %v, want the bad response as it is", err)
	}
}

// The local fallback reads the page as the all-local parser does.
func TestOutageFallsBackToTheLocalModels(t *testing.T) {
	dir := realModelDir(t)
	local, err := New(Options{ModelDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	want, err := local.ParsePage(context.Background(), loadFixture(t))
	if err != nil || !strings.Contains(want, "Quarterly Inventory Report") {
		t.Fatalf("local run: %q, %v", want, err)
	}
	logs := captureLog(t)
	p := fbParser(t, closedURL(t), dir, FallbackLocal)
	if st := p.Fallback(); !st.Ready || st.Mode != FallbackLocal {
		t.Fatalf("fallback status %+v", st)
	}
	ctx := context.Background()
	for page := 0; page < 2; page++ {
		got, err := p.ParsePage(ctx, loadFixture(t))
		if err != nil || got != want {
			t.Fatalf("page %d: %q, %v\nwant %q", page, got, err, want)
		}
	}
	onePerStage(t, logs.String())
}

// The server goes down in the middle of a document: later pages are read locally and the outage is logged once.
func TestServerGoingDownMidDocumentFallsBackOnLaterPages(t *testing.T) {
	dir := realModelDir(t)
	srv := oiptest.New(t, oiptest.Models())
	p := fbParser(t, srv.URL, dir, FallbackLocal)
	if err := p.Remote().Probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	logs := captureLog(t)
	ctx := context.Background()
	if _, err := p.ParsePage(ctx, loadFixture(t)); err != nil {
		t.Fatalf("page 1 on the server: %v", err)
	}
	if n := strings.Count(logs.String(), "[infer]"); n != 0 {
		t.Fatalf("logged while the server was up: %s", logs)
	}
	srv.Close()
	for page := 2; page <= 4; page++ {
		got, err := p.ParsePage(ctx, loadFixture(t))
		if err != nil || !strings.Contains(got, "Quarterly Inventory Report") {
			t.Fatalf("page %d: %q, %v", page, got, err)
		}
	}
	onePerStage(t, logs.String())
}

func TestFallbackMissingNeedsNoDownloadsAndOnlyStatsFiles(t *testing.T) {
	prof, _ := ProfileByName("latin")
	dir := t.TempDir()
	t.Setenv(LibEnv, filepath.Join(t.TempDir(), "none.so"))
	specs := FallbackSpecs(prof, Stages)
	if len(specs) != 3 {
		t.Fatalf("specs = %v", specs)
	}
	if got := FallbackMissing(dir, specs, true); len(got) != 4 || got[3] != "onnxruntime" {
		t.Errorf("empty dir: %v", got)
	}
	if got := FallbackMissing(dir, specs, false); len(got) != 3 {
		t.Errorf("without the runtime: %v", got)
	}
	// A file that is there counts, whatever its size: an image may ship its own weights.
	if err := os.WriteFile(filepath.Join(dir, LayoutModel.File), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := FallbackMissing(dir, specs[:1], false); len(got) != 0 {
		t.Errorf("an existing file counts as missing: %v", got)
	}
	if got := FallbackSpecs(prof, []string{StageDet}); len(got) != 1 || got[0].File != prof.Det.File {
		t.Errorf("one stage: %v", got)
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

func TestFallbackIdleSetting(t *testing.T) {
	for in, want := range map[string]time.Duration{"": DefaultFallbackIdle, "30s": 30 * time.Second, "2h": 2 * time.Hour, "0": -1, "0s": -1, "0m": -1} {
		if d, err := ParseFallbackIdle(in); err != nil || d != want {
			t.Errorf("%q: %v, %v; want %v", in, d, err, want)
		}
	}
	for _, bad := range []string{"soon", "-1m", "8760h", "10"} {
		if _, err := ParseFallbackIdle(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for cfg, want := range map[time.Duration]time.Duration{0: DefaultFallbackIdle, -1: 0, time.Minute: time.Minute} {
		if got := (&Remote{fallbackIdle: cfg}).FallbackIdle(); got != want {
			t.Errorf("Remote idle %v: %v, want %v", cfg, got, want)
		}
	}
	resetBadSettingWarnings()
	logs := captureLog(t)
	s, err := InferSettingsFromEnv(func(k string) string {
		return map[string]string{InferURLEnv: "http://127.0.0.1:1", InferFallbackIdleEnv: "whenever"}[k]
	})
	if err != nil || s.FallbackIdle != DefaultFallbackIdle || !strings.Contains(logs.String(), `"whenever" is not valid`) {
		t.Errorf("a bad idle value: %+v, %v, %s", s, err, logs)
	}
}
