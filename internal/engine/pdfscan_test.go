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
	fields int // N small filled-in form fields in a grid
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
		for i := 0; i < p.fields; i++ {
			fmt.Fprintf(&c, "BT /F1 9 Tf %d %d Td (Field %d: value %d) Tj ET\n", 72+(i%2)*250, 640-(i/2)*30, i, i*7)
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

// textLines is n lines of 100 characters of body text.
func textLines(n int) string {
	line := strings.Repeat("A real text page holds a lot of words in every line. ", 2)[:100]
	return strings.TrimSpace(strings.Repeat(line+"\n", n))
}

// footerBlock is a 3-line disclaimer of about 300 characters: a block at the foot of the page.
var footerBlock = func() string {
	var b strings.Builder
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&b, "Confidential notice %d: this copy may not be shared outside the company.\n", i)
	}
	return strings.TrimSpace(b.String())
}()

func has(list []int, n int) bool {
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}

// blockCoverage is the text-block coverage of the first page of a generated PDF, from the real pdftotext.
func blockCoverage(t *testing.T, pdf string) float64 {
	t.Helper()
	cov, err := pdfTextCoverage(t.Context(), pdf, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	return cov[0]
}

// The decision runs on the real poppler tools and real PDFs: only the page reader is a fake. The pages
// are the classes the cutoff was measured on: stamps, headers, footers, page numbers and forms over a scan
// (block coverage under 0.04) are read; text pages over a background, a templated report page (about 0.27)
// and a plain text page are not.
func TestScannedPageDecisionOnRealPDFs(t *testing.T) {
	templated := textLines(18)
	cases := []struct {
		name  string
		pages []testPDFPage
		ocr   []int // 1-based pages that must go to the page reader
	}{
		{"stamp scan", []testPDFPage{{text: stampText, pic: "image"}}, []int{1}},
		{"scan with no text layer", []testPDFPage{{pic: "image"}}, []int{1}},
		{"1-bit stencil scan with a stamped title", []testPDFPage{{text: stampText, pic: "stencil"}}, []int{1}},
		{"inline image scan with a stamped title", []testPDFPage{{text: stampText, pic: "inline"}}, []int{1}},
		{"footer scan", []testPDFPage{{pic: "image", footer: footerBlock}}, []int{1}},
		{"header and footer scan", []testPDFPage{{text: stampText, pic: "stencil", footer: footerBlock}}, []int{1}},
		{"form scan with 16 filled fields", []testPDFPage{{pic: "image", fields: 16}}, []int{1}},
		{"page number scan", []testPDFPage{{footer: "- 12 -", pic: "image"}}, []int{1}},
		{"cover page with real text", []testPDFPage{{text: coverText}}, nil},
		{"short last page", []testPDFPage{{text: textLines(55)}, {text: "- 12 -"}}, nil},
		{"dense text page over a background picture", []testPDFPage{{text: textLines(55), pic: "image"}}, nil},
		{"templated report page over a background", []testPDFPage{{text: templated, pic: "image"}}, nil},
		{"mixed", []testPDFPage{{text: coverText}, {text: stampText, pic: "image"}, {text: templated}, {pic: "stencil"}, {text: "- 5 -"}, {text: templated, pic: "inline"}}, []int{2, 4}},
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
			if reads.calls != len(c.ocr) || strings.Count(md, "OCR-READ") != 80*len(c.ocr) {
				t.Errorf("OCR ran %d times, want %d (pages %v)", reads.calls, len(c.ocr), c.ocr)
			}
			for i, p := range c.pages {
				if p.text != "" && !strings.Contains(squash(md), squash(strings.SplitN(p.text, "\n", 2)[0])) {
					t.Errorf("page %d lost its text layer", i+1)
				}
			}
		})
	}
	// The templated fixture really sits where the 500-page report measured (0.27), above the cutoff.
	if c := blockCoverage(t, buildTestPDF(t, testPDFPage{text: templated, pic: "image"})); c < 0.2 || c > 0.33 {
		t.Errorf("the templated page measures %v, want about 0.27", c)
	}
}

// A page read as a scan keeps every line of its text layer: OCR text first, then the layer lines that the
// OCR text does not contain, never twice. An empty reading leaves the layer.
func TestScannedPageMergesItsLayerWithoutDuplicates(t *testing.T) {
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	cases := []struct {
		name  string
		page  testPDFPage
		reads string
		want  map[string]int // text -> exactly this many times in the page
	}{
		{"a divider over a background; OCR read the title too", testPDFPage{text: "Chapter 3: Results", pic: "image"}, "chapter 3: RESULTS\nthe body", map[string]int{"chapter 3": 1}},
		{"a divider; OCR missed the title", testPDFPage{text: "Chapter 3: Results", pic: "image"}, "the body", map[string]int{"the body": 1, "Chapter 3: Results": 1}},
		{"a slide, OCR reads nothing", testPDFPage{text: "Quarterly results: revenue up", pic: "image"}, "", map[string]int{"Quarterly results": 1}},
		{"a footer scan; OCR reads a short body", testPDFPage{pic: "image", footer: footerBlock}, "THE-BODY", map[string]int{"THE-BODY": 1, "notice 3": 1, "notice 5": 1}},
		{"a footer scan; OCR reads nothing", testPDFPage{pic: "image", footer: footerBlock}, "", map[string]int{"notice 1": 1, "notice 5": 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pdf := buildTestPDF(t, c.page)
			reads := &pageOCR{read: func(int) (string, error) { return c.reads, nil }}
			md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
			if err != nil || reads.calls != 1 {
				t.Fatalf("calls = %d, err = %v", reads.calls, err)
			}
			for w, n := range c.want {
				if got := strings.Count(strings.ToLower(md), strings.ToLower(w)); got != n {
					t.Errorf("%q appears %d times, want %d: %q", w, got, n, md)
				}
			}
		})
	}
}

func TestMergeLayer(t *testing.T) {
	cases := [][3]string{
		{"Title\nBody line", "title body line and more", "title body line and more"},
		{"Title\nSecond line", "Title\nonly this", "Title\nonly this\n\nSecond line"},
		{"", "ocr", "ocr"},
		{"  \n ", "ocr", "ocr"},
		{"just the layer", "  ", "just the layer"},
		// matched on words, never inside a word: every layer line survives
		{"PAID", "unpaid invoices", "unpaid invoices\n\nPAID"},
		{"Ref 9981", "Ref 99812 total", "Ref 99812 total\n\nRef 9981"},
		{"5", "page 15 of 2025", "page 15 of 2025\n\n5"},
		{"cat", "concatenate strings", "concatenate strings\n\ncat"},
		{"Total due", "the total due is 5", "the total due is 5"},
	}
	for _, c := range cases {
		if got := mergeLayer(c[0], c[1]); got != c[2] {
			t.Errorf("mergeLayer(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

// A page read as a scan whose OCR fails ends the conversion, whatever the length of its text layer: never a
// 200 that holds only the layer. The class is the failure's own.
func TestScannedPageOCRFailureNeverReturnsTheLayer(t *testing.T) {
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	pages := map[string]testPDFPage{
		"footer scan":      {pic: "image", footer: footerBlock},
		"thin layer":       {text: stampText, pic: "image"},
		"slide over photo": {text: "Quarterly results: revenue up", pic: "image"},
	}
	failures := []struct {
		name string
		err  error
		want error
	}{
		{"stage 500", &oip.StatusError{Code: 500, Msg: "CUDA out of memory"}, ErrBackendUnavailable},
		{"malformed answer", fmt.Errorf("det: %w: the response is not valid JSON", oip.ErrBadResponse), ErrBackendUnavailable},
		{"local ORT error", errors.New("layout inference: ort: run failed"), ErrInternal},
		{"stage 400", &oip.StatusError{Code: 400, Msg: "bad input"}, ErrPageUnreadable},
		{"outage", fmt.Errorf("%w: down", oip.ErrInferUnavailable), ErrBackendUnavailable},
	}
	for pname, page := range pages {
		for _, f := range failures {
			t.Run(pname+"/"+f.name, func(t *testing.T) {
				pdf := buildTestPDF(t, page)
				reads := &pageOCR{read: func(int) (string, error) { return "", f.err }}
				md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
				if md != "" || !errors.Is(err, f.want) {
					t.Fatalf("md = %q, err = %v; want %v", md, err, f.want)
				}
			})
		}
	}
}

// With the block listing unknown (here: over its cap) a page under a full-page picture is read, not trusted.
func TestUnknownBlockCoverageReadsThePage(t *testing.T) {
	pdf := buildTestPDF(t, testPDFPage{text: textLines(18), pic: "image"})
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	old := textBlocksLimit
	t.Cleanup(func() { textBlocksLimit = old })
	textBlocksLimit = 100
	logs := captureLogs(t)
	reads := &pageOCR{read: func(int) (string, error) { return "OCR-READ", nil }}
	md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
	if err != nil || reads.calls != 1 || !strings.Contains(md, "OCR-READ") || strings.Count(logs.String(), "text block coverage unavailable") != 1 {
		t.Fatalf("calls = %d, md = %.40q, err = %v, log = %s", reads.calls, md, err, logs)
	}
}

// The block listing is asked for runs of the pages that passed the picture gate, at most blockChunkPages
// at a time, so that a long templated PDF stays far below the cap: 120 such pages in one listing exceed
// the lowered cap, in runs they fit, and none of them is read.
func TestBlockListingIsChunked(t *testing.T) {
	pages := make([]testPDFPage, 120)
	for i := range pages {
		pages[i] = testPDFPage{text: textLines(40), pic: "image"}
	}
	pdf := buildTestPDF(t, pages...)
	whole, err := runLimited(t.Context(), 1<<30, "pdftotext", "-bbox-layout", pdf, "-")
	if err != nil {
		t.Fatal(err)
	}
	old := textBlocksLimit
	t.Cleanup(func() { textBlocksLimit = old })
	textBlocksLimit = int64(len(whole)) * 3 / 4 // under the whole listing, over any run of blockChunkPages
	texts, err := pdfPageTexts(t.Context(), pdf)
	if err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)
	scanned := pdfScannedPages(t.Context(), pdf, texts)
	for i, sc := range scanned {
		if sc {
			t.Fatalf("page %d is read as a scan; log = %s", i+1, logs)
		}
	}
	if strings.Contains(logs.String(), "unavailable") {
		t.Errorf("log = %s", logs)
	}
}

// The cutoff can be set; a bad value warns once and the default stands.
func TestScanTextCoverageOverride(t *testing.T) {
	templated := buildTestPDF(t, testPDFPage{text: textLines(18), pic: "image"})
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	read := func() int {
		reads := &pageOCR{read: func(int) (string, error) { return "OCR-READ", nil }}
		if _, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), templated); err != nil {
			t.Fatal(err)
		}
		return reads.calls
	}
	t.Setenv(ScanTextCoverageEnv, "")
	if n := read(); n != 0 {
		t.Errorf("default cutoff: %d reads of a templated page", n)
	}
	t.Setenv(ScanTextCoverageEnv, "0.9")
	if n := read(); n != 1 {
		t.Errorf("cutoff 0.9: %d reads, want 1", n)
	}
	for _, bad := range []string{"abc", "0", "1", "-0.2", "2"} {
		t.Setenv(ScanTextCoverageEnv, bad)
		if got := scanTextCoverage(); got != defaultScanTextCoverage {
			t.Errorf("%q gave %v", bad, got)
		}
	}
}

// Without a reader a scan-like page with text keeps its text layer instead of being dropped.
func TestScannedPageWithTextKeptWithoutReader(t *testing.T) {
	pdf := buildTestPDF(t, testPDFPage{text: stampText, pic: "image"})
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	md, _, err := (&EIFDoclingEngine{}).Convert(t.Context(), pdf)
	if err != nil || !strings.Contains(md, "RECEIVED") {
		t.Fatalf("md = %q, err = %v; want the text layer", md, err)
	}
}

func TestPdfPageScannedRule(t *testing.T) {
	dense := strings.Repeat("word ", 100)
	const cut = 0.10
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
		{"stamp class maximum", stampText, []float64{0.97}, []float64{0.036}, true},
		{"dense text, covered, small block (a footer)", dense, []float64{0.97}, []float64{0.08}, true},
		{"templated page", dense, []float64{0.97}, []float64{0.267}, false},
		{"at the cutoff", stampText, []float64{1}, []float64{0.10}, false},
		{"short, partial picture", stampText, []float64{0.3}, []float64{0.01}, false},
		{"short, no picture", stampText, []float64{0}, []float64{0.01}, false},
		{"covered, blocks unknown", dense, []float64{1}, nil, true},
		{"covered, blocks unknown (-1)", dense, []float64{1}, []float64{-1}, true},
		{"picture unknown, 19 chars", "1234567890123456789", []float64{-1}, nil, true},
		{"picture unknown, 20 chars", "12345678901234567890", []float64{-1}, nil, false},
		{"no info, 19 chars", "1234567890123456789", nil, nil, true},
		{"no info, 30 chars", stampText + "xxxxxxxx", nil, nil, false},
	}
	for _, c := range cases {
		if got := pdfPageScanned([]string{c.text}, c.img, c.txt, cut)[0]; got != c.want {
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
	pdf := buildTestPDF(t, testPDFPage{text: stampText, pic: "image"})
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
