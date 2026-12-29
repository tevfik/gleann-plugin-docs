package engine

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/tesseract"
)

// The test binary doubles as a fake tesseract (see internal/tesseract): with
// FAKE_TESS_MODE set it prints a fixed text and exits instead of running tests.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_TESS_MODE") != "" {
		if f := os.Getenv("FAKE_TESS_ARGS"); f != "" {
			_ = os.WriteFile(f, []byte(strings.Join(os.Args[1:], " ")), 0o644)
		}
		os.Stdout.WriteString("geçersiz ışık\n")
		os.Exit(0)
	}
	// The embedded anydoc runs this binary again as its child process.
	if len(os.Args) == 3 && os.Args[1] == AnyDocChildCommand {
		if os.Getenv("FAKE_ANYDOC_CRASH") != "" {
			// What a stack overflow in the Rust code does.
			_ = syscall.Kill(os.Getpid(), syscall.SIGABRT)
			select {}
		}
		if err := RunAnyDocChild(os.Args[2], os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// useTesseract selects the engine with a fake executable (or none when bin is "").
func useTesseract(t *testing.T, bin string) *EIFDoclingEngine {
	t.Helper()
	t.Setenv(envEngine, "tesseract")
	t.Setenv(envONNX, "0") // does not apply to Tesseract
	t.Setenv(tesseract.BinEnv, bin)
	t.Setenv(tesseract.LangsEnv, "tur+eng")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "")
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	return eng
}

func fakeTesseract(t *testing.T) (bin, argsFile string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_TESS_MODE", "ok")
	t.Setenv("FAKE_TESS_ARGS", argsFile)
	return exe, argsFile
}

func writePNG(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, solid(64, 64)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "scan.png")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTesseractEngineReadsImages(t *testing.T) {
	bin, argsFile := fakeTesseract(t)
	eng := useTesseract(t, bin)
	if eng.tesseractReader() == nil {
		t.Fatal("GLEANN_DOCLING_ONNX_ENGINE=tesseract must install the Tesseract reader")
	}
	md, pages, err := eng.Convert(t.Context(), writePNG(t))
	if err != nil || pages != 1 || md != "geçersiz ışık" {
		t.Fatalf("md = %q, pages = %d, err = %v", md, pages, err)
	}
	raw, _ := os.ReadFile(argsFile)
	if got := string(raw); !strings.Contains(got, "stdout -l tur+eng --dpi 150") {
		t.Errorf("args = %q", got)
	}
	if !eng.IsAvailable() || !eng.ImageTextAvailable() {
		t.Error("the engine must report OCR as available")
	}
	b := eng.BackendStatus()
	if !b["tesseract"] || b["onnx-docparser"] {
		t.Errorf("backends = %v", b)
	}
	if slices.Contains(eng.MissingFormats(), ".png (OCR)") {
		t.Errorf("missing = %v", eng.MissingFormats())
	}
}

func TestTesseractMissingBinaryFailsOCRWithAClearError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	eng := useTesseract(t, "")
	if eng.tesseractReader() == nil {
		t.Fatal("the plugin must start with the engine selected and the binary missing")
	}
	_, _, err := eng.Convert(t.Context(), writePNG(t))
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("err = %v, want ErrBackendUnavailable (503)", err)
	}
	for _, want := range []string{"tesseract", "apt install", "brew install", "winget install", "choco install"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if eng.IsAvailable() {
		t.Error("IsAvailable with the binary missing")
	}
	b := eng.BackendStatus()
	if v, ok := b["tesseract"]; !ok || v {
		t.Errorf("health must show tesseract=false, got %v", b)
	}
	if !slices.Contains(eng.MissingFormats(), ".png (OCR)") || !slices.Contains(eng.MissingFormats(), ".pdf (scanned)") && b["pdftotext"] && b["pdftoppm"] {
		t.Errorf("missing = %v", eng.MissingFormats())
	}
}

func TestTesseractInvalidLangsFailOCR(t *testing.T) {
	bin, argsFile := fakeTesseract(t)
	eng := useTesseract(t, bin)
	t.Setenv(tesseract.LangsEnv, "tur;eng")
	eng.initHybrid()
	_, _, err := eng.Convert(t.Context(), writePNG(t))
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(argsFile); serr == nil {
		t.Error("tesseract ran with invalid languages")
	}
}

func TestTesseractOutputOverTheLimitIs413(t *testing.T) {
	err := classifyError(tesseract.ErrOutputTooLarge)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// A scanned PDF stops at the first page that cannot be read for want of the
// binary, with that error rather than the generic "no OCR available".
func TestTesseractMissingBinaryOnScannedPDF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	dir := t.TempDir()
	var buf bytes.Buffer
	if err := pngEncode(&buf); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(dir, "page.png")
	if err := os.WriteFile(img, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("pdftotext", "echo 'Permission Error: Copying of text from this document is not allowed.' >&2; exit 3")
	script("pdftoppm", `for last; do :; done; cp "`+img+`" "${last}-1.tif"`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	eng := useTesseract(t, "")
	eng.hybrid = tesseract.New(tesseract.Options{LookPath: func(string) (string, error) { return "", os.ErrNotExist }})
	pdf := filepath.Join(t.TempDir(), "s.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := eng.Convert(t.Context(), pdf)
	if !errors.Is(err, ErrBackendUnavailable) || !strings.Contains(err.Error(), "apt install") {
		t.Fatalf("err = %v", err)
	}
	// With the fake tesseract the same pages are read.
	bin, _ := fakeTesseract(t)
	t.Setenv(tesseract.BinEnv, bin)
	eng.initHybrid()
	md, _, err := eng.Convert(t.Context(), pdf)
	if err != nil || !strings.Contains(md, "ışık") {
		t.Fatalf("md = %q, err = %v", md, err)
	}
}

func TestTesseractHasNoTableDetector(t *testing.T) {
	bin, _ := fakeTesseract(t)
	eng := useTesseract(t, bin)
	// A digital page keeps its exact text: no page render, no OCR run.
	if got := eng.readDigitalPage(t.Context(), "/nonexistent.pdf", 1, "text layer", false); got != "text layer" {
		t.Errorf("got %q", got)
	}
}

// Tesseract is available but reads nothing (blank pages): the answer is an
// empty result, not "no OCR available".
func TestScannedPDFWithNoTextIsNotUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	dir := t.TempDir()
	var buf bytes.Buffer
	if err := pngEncode(&buf); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(dir, "page.png")
	os.WriteFile(img, buf.Bytes(), 0o644)
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("pdftotext", "echo 'Permission Error: Copying of text from this document is not allowed.' >&2; exit 3")
	script("pdftoppm", `for last; do :; done; cp "`+img+`" "${last}-1.tif"`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "b.pdf")
	os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600)

	// A reader that returns nothing: pages are blank.
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	eng := &EIFDoclingEngine{hybrid: blankOCR{}}
	md, _, err := eng.Convert(t.Context(), pdf)
	if err != nil || strings.TrimSpace(md) != "" {
		t.Fatalf("blank scan: %q, %v; want an empty result", md, err)
	}
	// A reader that fails on every page: the error says so and is not 503.
	_, _, err = (&EIFDoclingEngine{hybrid: failOCR{}}).Convert(t.Context(), pdf)
	if err == nil || errors.Is(err, ErrBackendUnavailable) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("failing OCR: %v", err)
	}
	// The same on the per-page route: the PDF has a text layer with one blank page.
	script("pdftotext", `printf ' \f'`)
	md, _, err = (&EIFDoclingEngine{hybrid: blankOCR{}}).Convert(t.Context(), pdf)
	if err != nil || strings.TrimSpace(md) != "" {
		t.Fatalf("blank scanned page: %q, %v; want an empty result", md, err)
	}
	_, _, err = (&EIFDoclingEngine{hybrid: failOCR{}}).Convert(t.Context(), pdf)
	if err == nil || errors.Is(err, ErrBackendUnavailable) || !strings.Contains(err.Error(), "OCR failed on page 1") {
		t.Fatalf("failing OCR, per page: %v", err)
	}
}

type blankOCR struct{ fakeOCR }

func (blankOCR) ParsePage(context.Context, image.Image) (string, error) { return "", nil }

type failOCR struct{ fakeOCR }

func (failOCR) ParsePage(context.Context, image.Image) (string, error) {
	return "", errors.New("boom")
}

func TestTesseractReadsPNGFilesDirectly(t *testing.T) {
	bin, argsFile := fakeTesseract(t)
	eng := useTesseract(t, bin)
	img := writePNG(t)
	md, err := eng.convertPageHybrid(t.Context(), img)
	if err != nil || !strings.Contains(md, "\u0131\u015f\u0131k") {
		t.Fatalf("%q, %v", md, err)
	}
	raw, _ := os.ReadFile(argsFile)
	if !strings.HasPrefix(string(raw), img+" stdout") {
		t.Errorf("tesseract must be given the page file itself, args = %q", raw)
	}
}
