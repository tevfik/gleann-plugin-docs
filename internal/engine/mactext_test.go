package engine

import (
	"context"
	"image"
	"strings"
	"testing"
)

func TestMisreadMac(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       bool
	}{
		{"Mac codes read as Windows ones", "classiÞcation coefÞcient deÞned", true},
		{"spread over pages", "classiÞcation\fcoefÞcient\fdeÞned", true},
		{"Icelandic", "Það er Þórður sem þekkir Þingvelli, Þjórsá og Þórsmörk", false},
		{"formula brackets of another font", "fðxÞdx þ gðyÞdy þ hðzÞdz", false},
		{"Turkish capitals", "KARÞILAÞTIRMA BAÞARI ÝÞLEM", false},
		{"one stray letter", "aÞb and plain text", false},
		{"plain text", "Straße “quoted” – dash", false},
	} {
		if got := misreadMac(strings.Split(tc.text, "\f")); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// wholeTable takes the whole page for a table.
type wholeTable struct{ fakeOCR }

func (wholeTable) TableBoxes(_ context.Context, img image.Image) ([]image.Rectangle, error) {
	return []image.Rectangle{img.Bounds()}, nil
}

// The text and the words of a table are both put right.
func TestMacTextOfAPDF(t *testing.T) {
	t.Setenv(envLayoutAll, "1")
	gap := strings.Repeat(" ", 30)
	pdf := buildTestPDF(t,
		testPDFPage{text: "The classi\\336cation is de\\336ned by a coef\\336cient, the \\322over\\337ow\\323 of 3\\3205 values."},
		testPDFPage{text: "Item" + gap + "Count\nPro\\336le" + gap + "12\nCof\\336n" + gap + "34\nPre\\336x" + gap + "56"})
	for name, tables := range map[string]pageParser{"text": fakeOCR{}, "table": wholeTable{}} {
		md, _, err := (&EIFDoclingEngine{hybrid: tables}).Convert(t.Context(), pdf)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"classification", "defined", "coefficient", "“overflow”", "3–5", "Profile", "Prefix"} {
			if !strings.Contains(md, want) {
				t.Errorf("%s: %q is missing in\n%s", name, want, md)
			}
		}
		if got := strings.Contains(md, "| Profile | 12 |"); got != (name == "table") {
			t.Errorf("%s: table found = %v in\n%s", name, got, md)
		}
	}
}
