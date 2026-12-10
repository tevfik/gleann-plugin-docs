package engine

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// layeredPDF is a PDF whose pages are the given text layers ("" = a scanned page), with fake poppler tools that
// render every page as the fixture picture.
func layeredPDF(t *testing.T, layers ...string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tools are shell scripts")
	}
	var text strings.Builder
	for _, l := range layers {
		if l == "" {
			l = " "
		}
		text.WriteString(l + `\f`)
	}
	tools := t.TempDir()
	for name, body := range map[string]string{
		"pdftotext": `printf '` + text.String() + `'`,
		"pdftoppm":  `for last; do :; done; cp "` + fixtureAbs(t) + `" "${last}-1.tif"`,
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "mixed.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return pdf
}

const digitalText = "A page with a real text layer, long enough to count as digital."

// pageOCR reads each page with a function of the call number (1-based).
type pageOCR struct {
	fakeOCR
	calls int
	read  func(call int) (string, error)
}

func (p *pageOCR) ParsePage(context.Context, image.Image) (string, error) {
	p.calls++
	return p.read(p.calls)
}

// A scanned page that a stage failed to read ends the conversion, whatever the failure: a document that lacks
// the page would be indexed as if the page were empty. An outage (and a local fallback that opened but failed to
// run) is a 503; anything else is a 422 that names the page.
func TestScannedPageFailureEndsTheConversion(t *testing.T) {
	outage := fmt.Errorf("%w: the server answered HTTP 503", oip.ErrInferUnavailable)
	cases := []struct {
		name        string
		err         error
		unavailable bool
		want        string
	}{
		{"bad response", fmt.Errorf("text recognition: %w: output is missing", oip.ErrBadResponse), true, "OCR failed on page %d"},
		{"input refused", &oip.StatusError{Code: 400, Msg: "bad input"}, false, "OCR failed on page %d"},
		{"over the order limit", fmt.Errorf("%w: 900 lines are over what the server orders and the local order model is not available", indra.ErrOrderLimit), true, "OCR failed on page %d"},
		{"outage", outage, true, "unavailable"},
		{"local run after a fallback", docparser.FallbackRunFailed("text recognition", outage, errors.New("logits shape [1 2 3]")), true, "failed to run"},
	}
	layouts := map[string]struct {
		layers []string
		first  int // the first scanned page
	}{
		"all scanned":           {[]string{"", ""}, 1},
		"digital then scanned":  {[]string{digitalText, ""}, 2},
		"scanned in the middle": {[]string{digitalText, "", digitalText}, 2},
	}
	for _, c := range cases {
		for lname, lay := range layouts {
			t.Run(c.name+"/"+lname, func(t *testing.T) {
				pdf := layeredPDF(t, lay.layers...)
				t.Setenv("GLEANN_DOCLING_VLM", "0")
				reads := &pageOCR{read: func(int) (string, error) { return "", c.err }}
				md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
				if err == nil || md != "" {
					t.Fatalf("md = %q, err = %v; want no document", md, err)
				}
				if got := errors.Is(err, ErrBackendUnavailable); got != c.unavailable {
					t.Errorf("ErrBackendUnavailable = %v, want %v: %v", got, c.unavailable, err)
				}
				if !c.unavailable && !errors.Is(err, ErrPageUnreadable) {
					t.Errorf("err = %v, want ErrPageUnreadable", err)
				}
				if want := strings.ReplaceAll(c.want, "%d", fmt.Sprint(lay.first)); !strings.Contains(err.Error(), want) {
					t.Errorf("%q lacks %q", err, want)
				}
			})
		}
	}
}

// A page with a usable text layer keeps its text when OCR is not needed, and a picture-free scanned page that
// reads fine is unaffected.
func TestScannedPagesThatReadAreKept(t *testing.T) {
	pdf := layeredPDF(t, digitalText, "", digitalText)
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	reads := &pageOCR{read: func(int) (string, error) { return "text read from the scan", nil }}
	md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
	if err != nil || strings.Count(md, "real text layer") != 2 || !strings.Contains(md, "read from the scan") || reads.calls != 1 {
		t.Fatalf("md = %q, calls = %d, err = %v", md, reads.calls, err)
	}
}

// With the page by page VLM route (no ONNX parser) a failed page fails the conversion: it used to return an empty
// 200 when every scanned page failed, and a document without those pages when only some did. The model file is
// not a model, so every read fails.
func TestVLMPageFailureEndsTheConversion(t *testing.T) {
	notAModel := filepath.Join(t.TempDir(), "model.eifm")
	if err := os.WriteFile(notAModel, []byte("not a model"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, layers := range map[string][]string{
		"all scanned": {"", ""},
		"mixed":       {digitalText, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			pdf := layeredPDF(t, layers...)
			t.Setenv("GLEANN_DOCLING_VLM", "1")
			eng := &EIFDoclingEngine{modelPath: notAModel}
			md, _, err := eng.Convert(t.Context(), pdf)
			if err == nil || md != "" {
				t.Fatalf("md = %q, err = %v; want no document", md, err)
			}
		})
	}
}

// A picture inside an Office file that needed OCR and could not be read fails the file, like a scanned page.
func TestEmbeddedPictureFailureEndsTheConversion(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "doc.docx")
	f, _ := os.Create(zipPath)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("word/media/image1.png")
	if err := png.Encode(w, solid(400, 300)); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	f.Close()
	bad := &oip.StatusError{Code: 400, Msg: "bad input"}
	reads := &pageOCR{read: func(int) (string, error) { return "", bad }}
	md, err := (&EIFDoclingEngine{hybrid: reads}).appendEmbeddedImageText(t.Context(), "body text", zipPath, "word/media")
	if !errors.Is(err, ErrPageUnreadable) || md != "" || !strings.Contains(err.Error(), "image1.png") {
		t.Fatalf("md = %q, err = %v", md, err)
	}
	reads = &pageOCR{read: func(int) (string, error) { return "", nil }}
	md, err = (&EIFDoclingEngine{hybrid: reads}).appendEmbeddedImageText(t.Context(), "body text", zipPath, "word/media")
	if err != nil || md != "body text" {
		t.Fatalf("a picture without text: md = %q, err = %v", md, err)
	}
}

// A picture of an Office file that cannot be written for the reader (a full disk) fails the file as a failure
// of the service; it is not skipped.
func TestEmbeddedPictureThatCannotBeWrittenIsInternal(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "doc.docx")
	f, _ := os.Create(zipPath)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("word/media/image1.png")
	if err := png.Encode(w, solid(400, 300)); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	f.Close()
	old, _ := tempRoot.Load().(string)
	t.Cleanup(func() { SetTempDir(old) })
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	SetTempDir(filepath.Join(blocker, "sub"))
	reads := &pageOCR{read: func(int) (string, error) { return "text", nil }}
	md, err := (&EIFDoclingEngine{hybrid: reads}).appendEmbeddedImageText(t.Context(), "body text", zipPath, "word/media")
	if !errors.Is(err, ErrInternal) || md != "" || reads.calls != 0 {
		t.Fatalf("md = %q, err = %v, calls = %d", md, err, reads.calls)
	}
}
