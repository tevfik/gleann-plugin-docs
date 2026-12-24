package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"log"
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

const testKey = "k3y-for-engine-tests"

// useRemote starts the engine with every OCR stage on the fake server. It sets
// the library path to a missing file: a conversion that works proves
// ONNX Runtime is never touched.
func useRemote(t *testing.T, url string) *EIFDoclingEngine {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, docparser.LatinDict.File), []byte(oiptest.TestDictionary()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	t.Setenv(docparser.ModelDirEnv, dir)
	t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "no-libonnxruntime.so"))
	t.Setenv(envOffline, "1")
	t.Setenv(envONNX, "")
	t.Setenv(envEngine, "")
	t.Setenv(envProfile, "")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "")
	t.Setenv(docparser.InferURLEnv, url)
	t.Setenv(docparser.InferTokenFileEnv, keyFile)
	t.Setenv(docparser.InferTokenEnv, "")
	for _, k := range []string{docparser.InferStagesEnv, docparser.InferAuthHeaderEnv, docparser.InferAllowPlainEnv, docparser.InferBinaryEnv,
		docparser.InferModelLayoutEnv, docparser.InferModelDetEnv, docparser.InferModelRecEnv,
		docparser.InferTimeoutEnv, docparser.InferMaxInflightEnv, docparser.InferMaxResponseEnv} {
		t.Setenv(k, "")
	}
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func png64(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, solid(96, 128)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "scan.png")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRemoteEngineReadsAnImageWithoutONNXRuntime(t *testing.T) {
	srv := oiptest.New(t, oiptest.Models())
	eng := useRemote(t, srv.URL)
	if eng.remote() == nil || !eng.remote().Status().Ready {
		t.Fatalf("remote not ready: %+v", eng.remote().Status())
	}
	md, pages, err := eng.Convert(context.Background(), png64(t))
	if err != nil || pages != 1 || !strings.Contains(md, oiptest.Text) {
		t.Fatalf("md = %q, pages = %d, err = %v", md, pages, err)
	}
	for _, rq := range srv.Requests() {
		if rq.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("%s %s lacks the key from the token file", rq.Method, rq.Path)
		}
	}
	b := eng.BackendStatus()
	if !b["remote-inference"] || !b["onnx-docparser"] {
		t.Errorf("backends = %v", b)
	}
	if !eng.ImageTextAvailable() || !eng.IsAvailable() {
		t.Error("OCR must be reported as available")
	}
}

// The same page read with tensors as text and as raw bytes gives the same document.
func TestRemoteBinaryTensorsGiveTheSameDocument(t *testing.T) {
	var docs []string
	for _, wire := range []string{"json", "binary"} {
		srv := oiptest.New(t, oiptest.Models())
		eng := useRemote(t, srv.URL)
		if wire == "binary" {
			t.Setenv(docparser.InferBinaryEnv, "1")
			eng = &EIFDoclingEngine{}
			eng.initHybrid()
			t.Cleanup(func() { _ = eng.Close() })
		}
		if got := eng.InferenceStatus()["wire"]; got != wire {
			t.Fatalf("wire = %v, want %s", got, wire)
		}
		md, _, err := eng.Convert(context.Background(), png64(t))
		if err != nil || !strings.Contains(md, oiptest.Text) {
			t.Fatalf("%s: %q, %v", wire, md, err)
		}
		for _, rq := range srv.Requests() {
			if rq.Method == http.MethodPost && (rq.Header.Get("Content-Type") == "application/octet-stream") != (wire == "binary") {
				t.Errorf("%s: sent as %s", wire, rq.Header.Get("Content-Type"))
			}
		}
		docs = append(docs, md)
	}
	if docs[0] != docs[1] {
		t.Errorf("json: %q\nbinary: %q", docs[0], docs[1])
	}
}

func TestRemoteServerDownAtStartupFailsOCRWith503AndRecovers(t *testing.T) {
	srv := oiptest.New(t, oiptest.Models())
	srv.NotReady.Store(true)
	eng := useRemote(t, srv.URL)
	if eng.hybrid == nil || !eng.ImageTextAvailable() {
		t.Fatal("the plugin must start with the server down and keep reporting OCR as available")
	}
	_, _, err := eng.Convert(context.Background(), png64(t))
	if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) {
		t.Fatalf("err = %v, want ErrBackendUnavailable", err)
	}
	if b := eng.BackendStatus(); b["remote-inference"] || b["onnx-docparser"] {
		t.Errorf("backends = %v", b)
	}
	if !strings.Contains(strings.Join(eng.MissingFormats(), " "), ".png (OCR)") {
		t.Errorf("missing formats during an outage = %v, want the OCR formats", eng.MissingFormats())
	}
	st := eng.InferenceStatus()
	if st["ready"] != false || st["reason"] != "not ready" {
		t.Errorf("status = %v", st)
	}
	// What /health may say holds neither the address nor the key.
	raw, _ := json.Marshal(st)
	for _, bad := range []string{srv.URL, strings.TrimPrefix(srv.URL, "http://"), testKey} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("the inference status leaks %q: %s", bad, raw)
		}
	}
	// The server comes up and a probe succeeds (the background probe does this every 30 s).
	srv.NotReady.Store(false)
	if err := eng.remote().Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if md, _, err := eng.Convert(context.Background(), png64(t)); err != nil || !strings.Contains(md, oiptest.Text) {
		t.Fatalf("after recovery: %q, %v", md, err)
	}
}

// A server that is down must not give a partial document: the digital page is
// kept as text, the scanned page after it stops the conversion with a 503.
func TestRemoteOutageIsFatalForScannedPagesAndNeverPartial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	dir := t.TempDir()
	img := png64(t)
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("pdftotext", `printf 'A digital page with a real text layer, long enough.\f \f'`)
	script("pdftoppm", `for last; do :; done; cp "`+img+`" "${last}-1.tif"`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "mixed.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := oiptest.New(t, oiptest.Models())
	srv.NotReady.Store(true)
	eng := useRemote(t, srv.URL)
	md, _, err := eng.Convert(context.Background(), pdf)
	if !errors.Is(err, ErrBackendUnavailable) || md != "" {
		t.Fatalf("md = %q, err = %v; want no document and ErrBackendUnavailable", md, err)
	}
	if n := eng.tableFailures.Load(); n != 1 {
		t.Errorf("table failures = %d, want 1 (the digital page kept its text)", n)
	}
	if got := eng.InferenceStatus()["table_failures"]; got != int64(1) {
		t.Errorf("health table_failures = %v", got)
	}

	// With the server up the same file converts, both pages.
	srv.NotReady.Store(false)
	if err := eng.remote().Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	md, _, err = eng.Convert(context.Background(), pdf)
	if err != nil || !strings.Contains(md, "A digital page") || !strings.Contains(md, oiptest.Text) {
		t.Fatalf("md = %q, err = %v", md, err)
	}
}

// A model removed from a server that stays up is an outage, not a page error:
// the conversion fails with 503 and no partial document, /health shows the
// stage not ready, and the model coming back is picked up by the next probe.
func TestModelRemovedMidDocumentIsAnOutageAndRecovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	dir := t.TempDir()
	img := png64(t)
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("pdftotext", `printf ' \f \f \f'`) // three scanned pages
	script("pdftoppm", `for last; do :; done; cp "`+img+`" "${last}-1.tif"`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "scans.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := oiptest.New(t, oiptest.Models())
	var layouts atomic.Int32
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		// The second page's layout call finds every model gone.
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "layout_publaynet/infer") && layouts.Add(1) == 2 {
			srv.Unload("layout_publaynet", "ppocrv5_mobile_det", "ppocrv5_latin_rec")
		}
		return false
	}
	eng := useRemote(t, srv.URL)
	md, _, err := eng.Convert(context.Background(), pdf)
	if !errors.Is(err, ErrBackendUnavailable) || !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
		t.Fatalf("md = %q, err = %v; want no document and ErrBackendUnavailable", md, err)
	}
	st := eng.InferenceStatus()
	if st["ready"] != false || st["reason"] != "model not found" {
		t.Errorf("health after the unload = %v, want ready=false reason=model not found", st)
	}
	if b := eng.BackendStatus(); b["remote-inference"] {
		t.Errorf("backends = %v", b)
	}
	// The circuit is open: a second conversion fails at once without calling the server.
	before := srv.Infers()
	if _, _, err := eng.Convert(context.Background(), pdf); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("second conversion: %v", err)
	}
	if srv.Infers() != before {
		t.Error("the open circuit still sent inference calls")
	}

	srv.Reload("layout_publaynet", "ppocrv5_mobile_det", "ppocrv5_latin_rec")
	if err := eng.remote().Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := eng.InferenceStatus(); st["ready"] != true {
		t.Errorf("health after the reload = %v", st)
	}
	md, _, err = eng.Convert(context.Background(), pdf)
	if err != nil || strings.Count(md, oiptest.Text) < 3 {
		t.Fatalf("after the model came back: %q, %v", md, err)
	}
}

func TestPerPageModelErrorKeepsTodaysBehaviourNot503(t *testing.T) {
	models := oiptest.Models()
	models["ppocrv5_mobile_det"].Infer = func(map[string]oip.Tensor) ([]oip.Tensor, error) {
		return nil, errors.New("model blew up")
	}
	srv := oiptest.New(t, models)
	eng := useRemote(t, srv.URL)
	_, _, err := eng.Convert(context.Background(), png64(t))
	if err == nil || errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("err = %v, want a plain error (500), not 503", err)
	}
	if !eng.remote().Status().Ready {
		t.Error("one failing page opened the circuit")
	}
}

func TestEmbeddedPictureOutageIsNotSilentlySkipped(t *testing.T) {
	srv := oiptest.New(t, oiptest.Models())
	srv.NotReady.Store(true)
	eng := useRemote(t, srv.URL)
	zipPath := filepath.Join(t.TempDir(), "doc.docx")
	f, _ := os.Create(zipPath)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("word/media/image1.png")
	if err := png.Encode(w, solid(400, 300)); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	f.Close()
	md, err := eng.appendEmbeddedImageText(context.Background(), "body text", zipPath, "word/media")
	if !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
		t.Fatalf("md = %q, err = %v; an outage must not return the document without its pictures", md, err)
	}
	srv.NotReady.Store(false)
	if err := eng.remote().Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	md, err = eng.appendEmbeddedImageText(context.Background(), "body text", zipPath, "word/media")
	if err != nil || !strings.Contains(md, oiptest.Text) {
		t.Fatalf("md = %q, err = %v", md, err)
	}
}

func TestBrokenRemoteSettingNeverFallsBackToLocalOCR(t *testing.T) {
	srv := oiptest.New(t, oiptest.Models())
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	for name, set := range map[string]func(){
		"userinfo in the URL": func() { t.Setenv(docparser.InferURLEnv, "http://user:pw@"+strings.TrimPrefix(srv.URL, "http://")) },
		"unknown stage":       func() { t.Setenv(docparser.InferStagesEnv, "det,table") },
		"bad model name":      func() { t.Setenv(docparser.InferModelDetEnv, "../etc/passwd") },
		"timeout range":       func() { t.Setenv(docparser.InferTimeoutEnv, "0") },
		"chinese + remote rec": func() {
			t.Setenv(envProfile, "chinese")
		},
		"plaintext to another host with a key": func() {
			t.Setenv(docparser.InferURLEnv, "http://gpu.example.invalid:8000")
		},
	} {
		useRemote(t, srv.URL) // sets every variable, so each case changes one
		set()
		logs.Reset()
		eng := &EIFDoclingEngine{}
		eng.initHybrid()
		if eng.hybrid != nil {
			t.Errorf("%s: the page parser started", name)
			eng.Close()
		}
		// It stopped because of the remote setting, not because nothing was installed.
		if !strings.Contains(logs.String(), "configured but unusable") {
			t.Errorf("%s: no 'configured but unusable' log line: %q", name, logs.String())
		}
		if strings.Contains(logs.String(), testKey) {
			t.Errorf("%s: the log holds the key", name)
		}
	}
}

func TestInferTokenSources(t *testing.T) {
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	t.Setenv(docparser.InferTokenFileEnv, "")
	t.Setenv(docparser.InferTokenEnv, "from-env")
	if got, err := inferToken("https://a.example"); err != nil || got != "from-env" {
		t.Fatalf("env: %q, %v", got, err)
	}
	if _, still := os.LookupEnv(docparser.InferTokenEnv); still {
		t.Error("the token variable is still in the environment after it was read (children would inherit it)")
	}

	// The settings file's key belongs to its own server only.
	if err := config.Save(&config.Config{InferURL: "https://a.example", InferToken: "from-config"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := inferToken("https://A.example:443/"); got != "from-config" {
		t.Errorf("same server (spelled differently): %q", got)
	}
	if got, _ := inferToken("https://b.example"); got != "" {
		t.Errorf("another server received the saved key: %q", got)
	}

	// A file beats the settings file; an unreadable one is an error that does not echo the path's content.
	f := filepath.Join(t.TempDir(), "k")
	os.WriteFile(f, []byte(" from-file \n"), 0o600)
	t.Setenv(docparser.InferTokenFileEnv, f)
	if got, _ := inferToken("https://a.example"); got != "from-file" {
		t.Errorf("file: %q", got)
	}
	t.Setenv(docparser.InferTokenFileEnv, filepath.Join(t.TempDir(), "missing"))
	if _, err := inferToken("https://a.example"); err == nil {
		t.Error("a missing token file was accepted")
	}
	big := filepath.Join(t.TempDir(), "big")
	os.WriteFile(big, bytes.Repeat([]byte("x"), maxTokenFile+10), 0o600)
	t.Setenv(docparser.InferTokenFileEnv, big)
	if _, err := inferToken("https://a.example"); err == nil {
		t.Error("an oversize token file was accepted")
	}
}

func TestWithoutAServerNothingChanges(t *testing.T) {
	t.Setenv(docparser.InferURLEnv, "")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	t.Setenv(docparser.ModelDirEnv, t.TempDir())
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	if eng.remote() != nil || eng.InferenceStatus() != nil {
		t.Error("a remote state without a configured server")
	}
	if _, ok := eng.BackendStatus()["remote-inference"]; ok {
		t.Error("/health lists remote-inference although none is configured")
	}
}

// With infer_binary on, a server that only takes JSON is found out and used as such, and /health says so.
func TestServerWithoutBinaryTensorsIsReadAsJSON(t *testing.T) {
	srv := oiptest.New(t, oiptest.Models())
	srv.NoBinary.Store(true)
	useRemote(t, srv.URL)
	t.Setenv(docparser.InferBinaryEnv, "1")
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	t.Cleanup(func() { _ = eng.Close() })
	for i := range 2 {
		md, _, err := eng.Convert(context.Background(), png64(t))
		if err != nil || !strings.Contains(md, oiptest.Text) {
			t.Fatalf("page %d: %q, %v", i, md, err)
		}
	}
	if st := eng.InferenceStatus(); st["wire"] != "json" || st["binary_refused"] != true || st["status"] != "ok" {
		t.Errorf("status = %v", st)
	}
	binary := 0
	for _, rq := range srv.Requests() {
		if rq.Header.Get("Content-Type") == "application/octet-stream" {
			binary++
		}
	}
	if binary < 2 || binary > 4 { // the calls of a page run at the same time
		t.Errorf("%d binary calls, want them to stop after two refusals", binary)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// At start the plugin downloads nothing that the settings make useless: no file of a stage that runs on the server,
// and none at all for the other stages when the parser cannot start for want of ONNX Runtime.
func TestStartDownloadsOnlyWhatTheSettingsNeed(t *testing.T) {
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	for _, c := range []struct {
		stages, onnx string
		want         []string
	}{
		{"", "", []string{"dict.txt"}},
		{"det,rec", "", nil},
		{"det,rec", "1", []string{"layout"}},
	} {
		srv := oiptest.New(t, oiptest.Models())
		useRemote(t, srv.URL) // no ONNX Runtime
		t.Setenv(docparser.ModelDirEnv, t.TempDir())
		t.Setenv(envOffline, "")
		t.Setenv(docparser.InferStagesEnv, c.stages)
		t.Setenv(envONNX, c.onnx)
		var got []string
		http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			got = append(got, r.URL.String())
			return nil, errors.New("no network in tests")
		})
		eng := &EIFDoclingEngine{}
		eng.initHybrid()
		_ = eng.Close()
		http.DefaultTransport = old
		if len(got) != len(c.want) {
			t.Errorf("stages %q, onnx %q: asked for %v, want %v", c.stages, c.onnx, got, c.want)
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(got[i], w) {
				t.Errorf("stages %q, onnx %q: asked for %v, want %v", c.stages, c.onnx, got, c.want)
			}
		}
	}
}
