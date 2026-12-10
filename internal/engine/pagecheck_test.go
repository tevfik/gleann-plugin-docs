package engine

import (
	"context"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPicturePagesFromList(t *testing.T) {
	list := `page   num  type   width height color comp bpc  enc interp  object ID x-ppi y-ppi size ratio
--------------------------------------------------------------------------------------------
   1     0 image     600   120  rgb     3   8  jpeg   no        12  0   150   150 20.1K 9.5%
   2     1 image     600   120  rgb     3   8  jpeg   no        12  0   150   150 20.1K 9.5%
   3     2 image     600   120  rgb     3   8  jpeg   no        12  0   150   150 20.1K 9.5%
   3     3 image    1200   800  rgb     3   8  jpeg   no        40  0   200   200  120K 4.2%
   3     4 smask    1200   800  gray    1   8  image  no        41  0   200   200  10K  1.0%
   4     5 image      32    32  rgb     3   8  image  no        50  0    72    72   3K  100%
   5     6 image     300   300  gray    1   8  jpx    no        60  0   300   300  30K  33%
   6     7 image     600   120  rgb     3   8  jpeg   no        12  0   150   150 20.1K 9.5%
`
	got := picturePagesFromList(list, 6)
	// Object 12 is on 4 of 6 pages (a logo): ignored. Page 3 has a real picture, page 5 too; page 4's is an icon.
	want := map[int]bool{3: true, 5: true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for p := range want {
		if !got[p] {
			t.Errorf("page %d missing: %v", p, got)
		}
	}
	// In a short document a repeated image still counts.
	if short := picturePagesFromList(list, 3); !short[1] || !short[2] {
		t.Errorf("short document: %v", short)
	}
}

func TestLooksTabular(t *testing.T) {
	law := "MADDE 53- İşyerinde işe başladığı günden itibaren, deneme süresi de içinde olmak üzere, en az bir yıl\n" +
		"çalışmış olan işçilere yıllık ücretli izin verilir.\nYıllık ücretli izin hakkından vazgeçilemez.\n" +
		"a) Bir yıldan beş yıla kadar (beş yıl dahil) olanlara ondört günden,\nb) Beş yıldan fazla onbeş yıldan az olanlara yirmi günden,\n"
	if looksTabular(law) {
		t.Error("law text taken for a table")
	}
	table := "ENFLASYON\nGSYH Deflatör Artışı, % Değişme\n68,2\n60,9\n33,9\n13,4\n8,5\nTÜFE Yıl Sonu, % Değişme\n64,8\n41,5\n17,5\n9,7\n7,0\n2023\n2024 (GT)\n2025 (P)\n"
	if !looksTabular(table) {
		t.Error("macro table not taken for a table")
	}
	textTable := "2.2 Metrics Definition\nWe measure section detection rate, hierarchy accuracy, content fidelity, and latency.\n" +
		"Metric\n\nDescription\n\nTarget\n\nSection Detection\n\nKnown headings found\n\n>= 90%\n\n" +
		"Hierarchy Accuracy\n\nCorrect parent-child edges\n\n>= 85%\n"
	if !looksTabular(textTable) {
		t.Error("text-heavy 3x3 table not taken for a table")
	}
}

// An inline image is never shared with another page, and masks and stencils do not count.
func TestPicturePagesFromListInlineAndMasks(t *testing.T) {
	list := `   1     0 image     400   300  rgb     3   8  jpeg   no  [inline]   150   150 20.1K 9.5%
   2     1 image     400   300  rgb     3   8  jpeg   no  [inline]   150   150 20.1K 9.5%
   3     2 image     400   300  rgb     3   8  jpeg   no  [inline]   150   150 20.1K 9.5%
   4     3 stencil  2480  3508  -       1   1  ccitt  no        70  0   300   300  60K  0.6%
   5     4 mask      400   300  -       1   1  image  no        71  0   150   150   1K  0.1%
`
	got := picturePagesFromList(list, 6)
	if !got[1] || !got[2] || !got[3] || got[4] || got[5] || len(got) != 3 {
		t.Errorf("got %v, want pages 1-3", got)
	}
}

// tableCounter is a page parser that counts the digital pages it is asked about.
type tableCounter struct {
	fakeOCR
	calls atomic.Int32
}

func (c *tableCounter) TableBoxes(context.Context, image.Image) ([]image.Rectangle, error) {
	c.calls.Add(1)
	return nil, nil
}

// Only the digital page with a picture is rendered for the layout; the other keeps its text layer unrendered.
// GLEANN_DOCLING_LAYOUT_ALL_PAGES=1 renders both again.
func TestDigitalPagesWithoutPictureSkipTheLayout(t *testing.T) {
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
	script("pdftotext", `printf 'The first page has a long enough text layer.\fThe second page has a picture under its text.\f'`)
	script("pdfimages", `printf '   2     0 image     800   600  rgb     3   8  jpeg   no        12  0   150   150 20.1K 9.5%%\n'`)
	script("pdftoppm", `for last; do :; done; cp "`+img+`" "${last}-1.tif"`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "two.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		all  string
		want int32
	}{{"", 1}, {"1", 2}} {
		t.Setenv(envLayoutAll, tc.all)
		c := &tableCounter{}
		md, _, err := (&EIFDoclingEngine{hybrid: c}).Convert(t.Context(), pdf)
		if err != nil || !strings.Contains(md, "first page") || !strings.Contains(md, "second page") {
			t.Fatalf("md = %q, err = %v", md, err)
		}
		if n := c.calls.Load(); n != tc.want {
			t.Errorf("%s=%q: layout on %d page(s), want %d", envLayoutAll, tc.all, n, tc.want)
		}
	}
}
