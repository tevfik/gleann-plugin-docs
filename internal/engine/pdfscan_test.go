package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// testPDFPage describes one page of a generated PDF: its text (Helvetica, lines from the top), a footer block
// at the bottom, and the picture that covers the whole page, as a scan does: "image" (a gray image), "stencil" (a
// 1-bit image mask, as CCITT and JBIG2 scanners write them) or "inline" (an inline image); "" for none.
type testPDFPage struct {
	text   string
	pic    string
	footer string
}

// buildTestPDF writes a small valid PDF (letter pages, an 8x8 gray image stretched over the page when asked)
// so the real poppler tools see what they see in an upload.
func buildTestPDF(t *testing.T, pages ...testPDFPage) string {
	t.Helper()
	for _, tool := range []string{"pdftotext", "pdfimages", "pdfinfo", "pdftoppm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s (poppler-utils) is not installed", tool)
		}
	}
	var objs []string // object n is objs[n-1]
	add := func(s string) int { objs = append(objs, s); return len(objs) }
	add("<< /Type /Catalog /Pages 2 0 R >>")
	add("") // pages, filled below
	font := add("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	img := add("<< /Type /XObject /Subtype /Image /Width 8 /Height 8 /ColorSpace /DeviceGray /BitsPerComponent 8 " +
		"/Filter /ASCIIHexDecode /Length 129 >>\nstream\n" + strings.Repeat("c0", 64) + ">\nendstream")
	mask := add("<< /Type /XObject /Subtype /Image /Width 8 /Height 8 /ImageMask true /BitsPerComponent 1 " +
		"/Filter /ASCIIHexDecode /Length 17 >>\nstream\n" + strings.Repeat("55", 8) + ">\nendstream")
	var kids []string
	for _, p := range pages {
		var c strings.Builder
		switch p.pic {
		case "image":
			c.WriteString("q 612 0 0 792 0 0 cm /Im0 Do Q\n")
		case "stencil":
			c.WriteString("q 612 0 0 792 0 0 cm /Im1 Do Q\n")
		case "inline":
			c.WriteString("q 612 0 0 792 0 0 cm\nBI /W 8 /H 8 /CS /G /BPC 8 /F /AHx ID\n" + strings.Repeat("c0", 64) + ">\nEI Q\n")
		}
		if p.text != "" {
			c.WriteString("BT /F1 12 Tf 14 TL 72 700 Td\n")
			for _, line := range strings.Split(p.text, "\n") {
				fmt.Fprintf(&c, "(%s) Tj T*\n", line)
			}
			c.WriteString("ET\n")
		}
		if p.footer != "" {
			c.WriteString("BT /F1 8 Tf 10 TL 72 80 Td\n")
			for _, line := range strings.Split(p.footer, "\n") {
				fmt.Fprintf(&c, "(%s) Tj T*\n", line)
			}
			c.WriteString("ET\n")
		}
		content := add(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", c.Len(), c.String()))
		page := add(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents %d 0 R "+
			"/Resources << /Font << /F1 %d 0 R >> /XObject << /Im0 %d 0 R /Im1 %d 0 R >> >> >>", content, font, img, mask))
		kids = append(kids, fmt.Sprintf("%d 0 R", page))
	}
	objs[1] = fmt.Sprintf("<< /Type /Pages /Count %d /Kids [%s] >>", len(pages), strings.Join(kids, " "))

	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	path := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	stampText = "RECEIVED 2024-05-01 PAID" // 22 characters: over the old 20-character threshold
	coverText = "Annual Report 2024"
)

// denseBody is a page of body text: 55 lines of 100 characters, which covers over half of a letter page.
func denseBody() string {
	line := strings.Repeat("A real text page holds a lot of words in every line. ", 2)[:100]
	return strings.TrimSpace(strings.Repeat(line+"\n", 55))
}

// footerBlock is a 3-line disclaimer of about 300 characters: a block at the foot of the page.
var footerBlock = strings.TrimSpace(strings.Repeat("This copy is confidential and may not be shared outside the company.\n", 5)[:312])

func has(list []int, n int) bool {
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}

// The decision runs on the real poppler tools and real PDFs: only the page reader is a fake.
func TestScannedPageDecisionOnRealPDFs(t *testing.T) {
	body := denseBody()
	cases := []struct {
		name  string
		pages []testPDFPage
		ocr   []int // 1-based pages that must go to the page reader
	}{
		{"scan with a stamped title", []testPDFPage{{stampText, "image", ""}}, []int{1}},
		{"scan with no text layer", []testPDFPage{{"", "image", ""}}, []int{1}},
		{"1-bit stencil scan with a stamped title", []testPDFPage{{stampText, "stencil", ""}}, []int{1}},
		{"inline image scan with a stamped title", []testPDFPage{{stampText, "inline", ""}}, []int{1}},
		{"scan with a 312-character footer block", []testPDFPage{{"", "image", footerBlock}}, []int{1}},
		{"scan with a title and a footer block", []testPDFPage{{stampText, "stencil", footerBlock}}, []int{1}},
		{"cover page with real text", []testPDFPage{{coverText, "", ""}}, nil},
		{"short last page", []testPDFPage{{body, "", ""}, {"- 12 -", "", ""}}, nil},
		{"dense text page over a background picture", []testPDFPage{{body, "image", ""}}, nil},
		{"mixed", []testPDFPage{{coverText, "", ""}, {stampText, "image", ""}, {body, "", ""}, {"", "stencil", ""}, {"- 5 -", "", ""}, {body, "inline", ""}}, []int{2, 4}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pdf := buildTestPDF(t, c.pages...)
			t.Setenv("GLEANN_DOCLING_VLM", "0")
			reads := &pageOCR{read: func(int) (string, error) { return strings.Repeat("OCR-READ ", 80), nil }}
			md, n, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
			if err != nil || n != len(c.pages) {
				t.Fatalf("pages = %d, err = %v", n, err)
			}
			if reads.calls != len(c.ocr) || strings.Count(md, "OCR-READ ") != 80*len(c.ocr) {
				t.Errorf("OCR ran %d times, want %d (pages %v)", reads.calls, len(c.ocr), c.ocr)
			}
			for i, p := range c.pages {
				if p.text != "" && !has(c.ocr, i+1) && !strings.Contains(squash(md), squash(strings.SplitN(p.text, "\n", 2)[0])) {
					t.Errorf("page %d lost its text layer", i+1)
				}
			}
		})
	}
}

// A page that is read as a scan keeps its text layer when OCR has nothing to say, and keeps what only the
// layer holds next to a partial reading.
func TestScannedPageKeepsItsLayerWhenOCRReadsLess(t *testing.T) {
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	slide := "Quarterly results: revenue up 12 percent" // 40 characters of real text over a full-page photo
	cases := []struct {
		name  string
		page  testPDFPage
		reads string
		want  []string
	}{
		{"thin slide, OCR reads nothing", testPDFPage{slide, "image", ""}, "", []string{"Quarterly results"}},
		{"footer only, OCR reads a short body", testPDFPage{"", "image", footerBlock}, "THE-BODY", []string{"THE-BODY", "confidential"}},
		{"footer, OCR reads nothing", testPDFPage{"", "image", footerBlock}, "", []string{"confidential"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pdf := buildTestPDF(t, c.page)
			reads := &pageOCR{read: func(int) (string, error) { return c.reads, nil }}
			md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
			if err != nil || reads.calls != 1 {
				t.Fatalf("calls = %d, err = %v", reads.calls, err)
			}
			for _, w := range c.want {
				if !strings.Contains(md, w) {
					t.Errorf("%q is missing: %q", w, md)
				}
			}
		})
	}
}

// When OCR fails on a page that has a text layer: a substantial layer is kept (the page reads as it did before
// OCR was asked for) and logged; a thin one (a title, a header) ends the conversion with the class of the
// failure; an outage always ends it, because it is retryable.
func TestScannedPageOCRFailureWithALayer(t *testing.T) {
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	badInput := &oip.StatusError{Code: 400, Msg: "bad input"}
	outage := fmt.Errorf("%w: down", oip.ErrInferUnavailable)
	cases := []struct {
		name    string
		page    testPDFPage
		failure error
		want    error // nil: the layer is kept
	}{
		{"substantial layer, input refused", testPDFPage{"", "image", footerBlock}, badInput, nil},
		{"substantial layer, stage fails", testPDFPage{"", "image", footerBlock}, &oip.StatusError{Code: 500}, nil},
		{"thin layer, input refused", testPDFPage{stampText, "image", ""}, badInput, ErrPageUnreadable},
		{"thin layer, local failure", testPDFPage{stampText, "image", ""}, errors.New("ort: run failed"), ErrInternal},
		{"substantial layer, outage", testPDFPage{"", "image", footerBlock}, outage, ErrBackendUnavailable},
		{"thin layer, outage", testPDFPage{stampText, "image", ""}, outage, ErrBackendUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pdf := buildTestPDF(t, c.page)
			logs := captureLogs(t)
			reads := &pageOCR{read: func(int) (string, error) { return "", c.failure }}
			md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
			if c.want == nil {
				if err != nil || !strings.Contains(md, "confidential") || !strings.Contains(logs.String(), "text layer is kept") {
					t.Fatalf("md = %q, err = %v, log = %s", md, err, logs)
				}
				return
			}
			if !errors.Is(err, c.want) || md != "" {
				t.Fatalf("md = %q, err = %v; want %v", md, err, c.want)
			}
		})
	}
}

// Without a reader a scan-like page with text keeps its text layer instead of being dropped.
func TestScannedPageWithTextKeptWithoutReader(t *testing.T) {
	pdf := buildTestPDF(t, testPDFPage{stampText, "image", ""})
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	md, _, err := (&EIFDoclingEngine{}).Convert(t.Context(), pdf)
	if err != nil || !strings.Contains(md, "RECEIVED") {
		t.Fatalf("md = %q, err = %v; want the text layer", md, err)
	}
}

func TestPdfPageScannedRule(t *testing.T) {
	dense := strings.Repeat("word ", 100)
	cases := []struct {
		name string
		text string
		img  []float64
		txt  []float64
		want bool
	}{
		{"empty", "", []float64{0}, nil, true},
		{"empty, nothing known", "  \n", nil, nil, true},
		{"short, covered, small block", stampText, []float64{0.97}, []float64{0.01}, true},
		{"dense text, covered, small block (a footer)", dense, []float64{0.97}, []float64{0.08}, true},
		{"dense text, covered, big blocks", dense, []float64{0.97}, []float64{0.6}, false},
		{"short, covered, blocks over the limit", stampText, []float64{1}, []float64{0.4}, false},
		{"short, partial picture", stampText, []float64{0.3}, []float64{0.01}, false},
		{"short, no picture", stampText, []float64{0}, []float64{0.01}, false},
		{"covered, blocks unknown: dense layer", dense, []float64{1}, nil, false},
		{"covered, blocks unknown: short layer", stampText, []float64{1}, []float64{-1}, true},
		{"picture unknown, 19 chars", "1234567890123456789", []float64{-1}, nil, true},
		{"picture unknown, 20 chars", "12345678901234567890", []float64{-1}, nil, false},
		{"no info, 19 chars", "1234567890123456789", nil, nil, true},
		{"no info, 30 chars", stampText + "xxxxxxxx", nil, nil, false},
	}
	for _, c := range cases {
		if got := pdfPageScanned([]string{c.text}, c.img, c.txt)[0]; got != c.want {
			t.Errorf("%s: scanned = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParsePdfImagesAndPageSize(t *testing.T) {
	info := []byte("Pages: 3\nPage    1 size: 612 x 792 pts (letter)\nPage    2 size: 595.276 x 841.89 pts (A4)\nPage    3 size: 612 x 792 pts (letter) rot: 90\n")
	areas := parsePageAreas(info, 3)
	if areas[0] != 612*792 || areas[1] < 500000 || areas[2] != 612*792 {
		t.Fatalf("areas = %v", areas)
	}
	list := []byte(`page   num  type   width height color comp bpc  enc interp  object ID x-ppi y-ppi size ratio
--------------------------------------------------------------------------------------------
   1     0 image    1275  1650  gray    1   8  image  no         7  0   150   150 90.1K  4.3%
   1     1 smask    1275  1650  gray    1   8  image  no         7  0   150   150 90.1K  4.3%
   2     2 image     100   100  rgb     3   8  image  no         9  0   150   150  1.1K  4.3%
   3     3 stencil  2550  3300  -       1   1  ccitt  no         7  0   300   300    4B 0.0%
`)
	cov := parseImageCoverage(list, areas)
	if cov[0] < 0.99 || cov[1] > 0.01 || cov[2] < 0.99 || cov[2] > 1 {
		t.Errorf("coverage = %v, want [~1 ~0 1]", cov)
	}
	// Real rows of pdfimages 24.02: an inline image has "[inline]" in place of the object ID.
	inline := []byte("   1     0 image       8     8  gray    1   8  image  no   [inline]   0.941 0.727    0B 0.0%\n")
	if c := parseImageCoverage(inline, []float64{612 * 792}); c[0] < 0.99 {
		t.Errorf("an inline full-page image covers %v", c)
	}
}

func TestParseTextCoverage(t *testing.T) {
	out := []byte(`<doc>
  <page width="612.000000" height="792.000000">
    <flow><block xMin="0.0" yMin="0.0" xMax="306.0" yMax="396.0"></block></flow>
  </page>
  <page width="612.000000" height="792.000000">
    <flow><block xMin="72" yMin="700" xMax="540" yMax="720"></block><block xMin="72" yMin="740" xMax="540" yMax="760"></block></flow>
  </page>
</doc>`)
	cov := parseTextCoverage(out, 2, 4)
	if cov[0] != -1 || cov[1] != 0.25 || cov[2] < 0.038 || cov[2] > 0.039 || cov[3] != -1 {
		t.Errorf("coverage = %v", cov)
	}
	if parseTextCoverage([]byte("<doc></doc>"), 1, 1) != nil {
		t.Error("a listing without a page gave coverage")
	}
}

// The helpers run on untrusted PDFs: a runaway output is cut at its limit and a slow tool at its deadline; the
// figures are then unknown, the 20-character rule applies and the document logs it once.
func TestPopplerHelpersAreBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script tools")
	}
	pdf := buildTestPDF(t, testPDFPage{stampText, "image", ""})
	fake := func(name, body string) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	cases := []struct {
		name, tool, body string
		limit            *int64
	}{
		{"output over the limit", "pdfimages", `yes 'page num type' | head -c 400000000`, &imagesListLimit},
		{"no answer in time", "pdfinfo", `exec sleep 20`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oldLimit, oldTimeout := imagesListLimit, popplerTimeout
			t.Cleanup(func() { imagesListLimit, popplerTimeout = oldLimit, oldTimeout })
			imagesListLimit, popplerTimeout = 1<<16, 300*time.Millisecond
			fake(c.tool, c.body)
			logs := captureLogs(t)
			start := time.Now()
			reads := &pageOCR{read: func(int) (string, error) { return "OCR-READ", nil }}
			md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
			if err != nil || time.Since(start) > 10*time.Second {
				t.Fatalf("err = %v after %v", err, time.Since(start))
			}
			// 22 characters and no figure: the character rule keeps the text layer; the log says so once.
			if reads.calls != 0 || !strings.Contains(md, "RECEIVED") || strings.Count(logs.String(), "coverage unavailable") != 1 {
				t.Errorf("calls = %d, md = %q, log = %s", reads.calls, md, logs)
			}
		})
	}
	// runLimited itself.
	fake("noisy", `yes | head -c 5000000`)
	if _, err := runLimited(t.Context(), 1000, "noisy"); !errors.Is(err, errPopplerOutput) {
		t.Errorf("err = %v", err)
	}
}

func squash(s string) string { return strings.Join(strings.Fields(s), "") }
