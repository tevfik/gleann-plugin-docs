package indra

import (
	"image"
	"image/color"
	"os"
	"testing"

	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// openTestModel opens the Indra models from GLEANN_INDRA_MODELS (the installed ones are not used: tests never read
// the user's home) and skips when they or ONNX Runtime are missing.
func openTestModel(t *testing.T) *Model {
	t.Helper()
	dir := os.Getenv(ModelDirEnv)
	if dir == "" || !Installed(dir) {
		t.Skipf("%s unset or the 1.2.0 models are not there", ModelDirEnv)
	}
	if _, err := docparser.FindORTLibrary(); err != nil {
		t.Skipf("ONNX Runtime not found: %v", err)
	}
	m, err := Open(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

// textPage draws lines of text (basicfont scaled 3x, black on white) on a w x h page, the first at y.
func textPage(w, h, x, y int, lines []string) *Gray {
	const scale = 3
	small := image.NewGray(image.Rect(0, 0, w/scale, h/scale))
	for i := range small.Pix {
		small.Pix[i] = 255
	}
	d := font.Drawer{Dst: small, Src: image.NewUniform(color.Gray{0}), Face: basicfont.Face7x13}
	for i, l := range lines {
		d.Dot = fixed.P(x/scale, y/scale+i*18)
		d.DrawString(l)
	}
	big := image.NewGray(image.Rect(0, 0, w, h))
	draw.NearestNeighbor.Scale(big, big.Bounds(), small, small.Bounds(), draw.Src, nil)
	return FromImage(big)
}

func texts(ls []Line) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Text
	}
	return out
}

var pageLines = []string{
	"The quick brown fox jumps over the lazy dog",
	"Pack my box with five dozen liquor jugs",
	"How vexingly quick daft zebras jump",
}

// The Go pipeline on a fixed synthetic page: the lines are found, read with 1.2.0's logits head, and ordered.
func TestPipelineFixedPage(t *testing.T) {
	m := openTestModel(t)
	g := textPage(1200, 600, 60, 90, pageLines)
	boxes, err := m.Detect(g)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes) != len(pageLines) {
		t.Fatalf("%d boxes, want %d", len(boxes), len(pageLines))
	}
	lines, err := m.Recognize(g, boxes)
	if err != nil {
		t.Fatal(err)
	}
	var edits, chars int
	for i, l := range lines {
		want := pageLines[i]
		edits += lev([]rune(l.Text), []rune(want))
		chars += len([]rune(want))
		if l.Conf < minConf || l.Conf > 1 {
			t.Errorf("line %d: confidence %.3f", i, l.Conf)
		}
		if len(l.Toks) == 0 {
			t.Errorf("line %d: no token positions", i)
		}
	}
	if cer := float64(edits) / float64(chars); cer > 0.05 {
		t.Errorf("CER %.3f on a clean synthetic page: %q", cer, texts(lines))
	}
	lay, err := m.ReadingOrder(g, lines)
	if err != nil {
		t.Fatal(err)
	}
	for i, o := range lay.Order {
		if o != i {
			t.Fatalf("reading order %v, want top to bottom", lay.Order)
		}
	}
	if len(lay.Cls) != len(lines)*nClasses || len(lay.Same) != len(lines)*len(lines) {
		t.Errorf("layout sizes: cls %d same %d for %d lines", len(lay.Cls), len(lay.Same), len(lines))
	}
}
