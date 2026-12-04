package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testPDFPage describes one page of a generated PDF: its text (Helvetica, one line) and whether a raster image
// covers the whole page, as a scan does.
type testPDFPage struct {
	text  string
	image bool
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
	var kids []string
	for _, p := range pages {
		var c strings.Builder
		if p.image {
			c.WriteString("q 612 0 0 792 0 0 cm /Im0 Do Q\n")
		}
		if p.text != "" {
			c.WriteString("BT /F1 12 Tf 14 TL 72 700 Td\n")
			for _, line := range strings.Split(p.text, "\n") {
				fmt.Fprintf(&c, "(%s) Tj T*\n", line)
			}
			c.WriteString("ET\n")
		}
		content := add(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", c.Len(), c.String()))
		page := add(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents %d 0 R "+
			"/Resources << /Font << /F1 %d 0 R >> /XObject << /Im0 %d 0 R >> >> >>", content, font, img))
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

// The decision runs on the real poppler tools and a real PDF: only the page reader is a fake.
func TestScannedPageDecisionOnRealPDFs(t *testing.T) {
	body := strings.TrimSpace(strings.Repeat("A real text page holds a lot of words, line after line.\n", 12))
	cases := []struct {
		name  string
		pages []testPDFPage
		ocr   []int // 1-based pages that must go to the page reader
	}{
		{"scan with a stamped title", []testPDFPage{{stampText, true}}, []int{1}},
		{"scan with no text layer", []testPDFPage{{"", true}}, []int{1}},
		{"cover page with real text", []testPDFPage{{coverText, false}}, nil},
		{"short last page", []testPDFPage{{body, false}, {"- 12 -", false}}, nil},
		{"text page over a background picture", []testPDFPage{{body, true}}, nil},
		{"mixed", []testPDFPage{{coverText, false}, {stampText, true}, {body, false}, {"", true}, {"- 5 -", false}}, []int{2, 4}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pdf := buildTestPDF(t, c.pages...)
			t.Setenv("GLEANN_DOCLING_VLM", "0")
			reads := &pageOCR{read: func(int) (string, error) { return "OCR-READ", nil }}
			md, n, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), pdf)
			if err != nil || n != len(c.pages) {
				t.Fatalf("pages = %d, err = %v", n, err)
			}
			if reads.calls != len(c.ocr) || strings.Count(md, "OCR-READ") != len(c.ocr) {
				t.Errorf("OCR ran %d times, want %d (pages %v); md = %q", reads.calls, len(c.ocr), c.ocr, md)
			}
			for i, p := range c.pages {
				isOCR := false
				for _, o := range c.ocr {
					isOCR = isOCR || o == i+1
				}
				if p.text != "" && !isOCR && !strings.Contains(squash(md), squash(strings.SplitN(p.text, "\n", 2)[0])) {
					t.Errorf("page %d lost its text layer: %q", i+1, md)
				}
			}
		})
	}
}

// Without a reader a page with a stamped title and a picture keeps its text layer instead of being dropped.
func TestScannedPageWithTextKeptWithoutReader(t *testing.T) {
	pdf := buildTestPDF(t, testPDFPage{stampText, true})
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
		cov  []float64
		want bool
	}{
		{"empty", "", []float64{0}, true},
		{"empty, coverage unknown", "  \n", nil, true},
		{"short, covered", stampText, []float64{0.97}, true},
		{"short, partial picture", stampText, []float64{0.3}, false},
		{"short, no picture", stampText, []float64{0}, false},
		{"dense, covered", dense, []float64{1}, false},
		{"unknown, 19 chars", "1234567890123456789", []float64{-1}, true},
		{"unknown, 20 chars", "12345678901234567890", []float64{-1}, false},
		{"no info, 19 chars", "1234567890123456789", nil, true},
		{"no info, 30 chars", stampText + "xxxxxxxx", nil, false},
	}
	for _, c := range cases {
		if got := pdfPageScanned([]string{c.text}, c.cov)[0]; got != c.want {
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
`)
	cov := parseImageCoverage(list, areas)
	if cov[0] < 0.99 || cov[1] > 0.01 || cov[2] != 0 {
		t.Errorf("coverage = %v, want [~1 ~0 0]", cov)
	}
}

func squash(s string) string { return strings.Join(strings.Fields(s), "") }
