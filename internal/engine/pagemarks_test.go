package engine

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/parser"
)

// gleann asks for page marks (X-Gleann-Page-Marks: 1): each page's text starts with "--- Page N ---", N the page's
// own number (a page without text gets no mark and keeps its number); without the request the text is as before.
func TestPageMarks(t *testing.T) {
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	// page 1 scanned, page 2 digital, page 3 scanned and read as empty, page 4 scanned
	pdf := layeredPDF(t, "", digitalText, "", "")
	ocr := func(n int) (string, error) {
		return map[int]string{1: "first scan page", 2: "", 3: "fourth scan page"}[n], nil
	}
	md, pages, err := (&EIFDoclingEngine{hybrid: &pageOCR{read: ocr}}).Convert(WithPageMarks(t.Context()), pdf)
	if err != nil || pages != 4 {
		t.Fatalf("pages %d, err %v", pages, err)
	}
	want := []string{"--- Page 1 ---\n\nfirst scan page", "--- Page 2 ---\n\n", "--- Page 4 ---\n\nfourth scan page"}
	at := 0
	for _, w := range want {
		i := strings.Index(md[at:], w)
		if i < 0 {
			t.Fatalf("%q not in order in:\n%s", w, md)
		}
		at += i + len(w)
	}
	if strings.Contains(md, "Page 3") || !strings.Contains(md, "real text layer") {
		t.Errorf("md:\n%s", md)
	}

	plain, _, err := (&EIFDoclingEngine{hybrid: &pageOCR{read: ocr}}).Convert(t.Context(), pdf)
	words := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if err != nil || strings.Contains(plain, "--- Page") || words(plain) != words(parser.WithoutPageMarks(md)) {
		t.Errorf("without the request: %v\n%q\nmarked, marks removed:\n%q", err, plain, parser.WithoutPageMarks(md))
	}
}

// A document without a text layer is rendered in batches (renderPages): the marks carry the page's own number in the later
// batches too, and a blank page gets none and leaves its number out.
func TestPageMarksAcrossBatches(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip(err)
	}
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "1")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	pdf, blank, last := buildTestPDF(t, make([]testPDFPage, 2*renderPages+1)...), renderPages+2, 2*renderPages+1
	eng := func() *EIFDoclingEngine {
		n := 0
		return &EIFDoclingEngine{hybrid: &pageOCR{read: func(int) (string, error) {
			if n++; n == blank {
				return " ", nil
			}
			return fmt.Sprintf("text of sheet %d.", n), nil
		}}}
	}
	md, pages, err := eng().Convert(WithPageMarks(t.Context()), pdf)
	if err != nil || pages != last {
		t.Fatalf("pages %d, err %v", pages, err)
	}
	for n := 1; n <= last; n++ {
		want := fmt.Sprintf("--- Page %d ---\n\ntext of sheet %d.", n, n)
		if got := strings.Count(md, want); got != 1 && n != blank {
			t.Errorf("page %d: %d times %q in:\n%s", n, got, want, md)
		}
	}
	if strings.Contains(md, fmt.Sprintf("--- Page %d ---", blank)) || strings.Count(md, "--- Page ") != last-1 {
		t.Errorf("marks:\n%s", md)
	}
	plain, pages, err := eng().Convert(t.Context(), pdf)
	if err != nil || pages != last || strings.Contains(plain, "--- Page ") || strings.Count(plain, "\n\n---\n\n") != last-1 {
		t.Errorf("without the request: pages %d, err %v\n%s", pages, err, plain)
	}
}

// A line of a page's own text that reads like a mark is escaped when marks are on, and left alone otherwise.
func TestPageMarkLookalikeInAPDF(t *testing.T) {
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	pdf := buildTestPDF(t, testPDFPage{text: "The old report had this line:\n--- Page 7 ---"})
	ctx := WithPageMarks(t.Context())
	md, _, err := (&EIFDoclingEngine{}).Convert(ctx, pdf)
	if err != nil || !strings.HasPrefix(md, "--- Page 1 ---\n\n") || !strings.Contains(md, "\n\\--- Page 7 ---") || !PageMarksWritten(ctx) {
		t.Errorf("marked: %v, written %v\n%s", err, PageMarksWritten(ctx), md)
	}
	md, _, err = (&EIFDoclingEngine{}).Convert(t.Context(), pdf)
	if err != nil || !strings.Contains(md, "\n--- Page 7 ---") {
		t.Errorf("plain: %v\n%s", err, md)
	}
}
