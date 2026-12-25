package indra

import (
	"context"
	"image"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

var allTurns = []int{docparser.TurnHalf, docparser.TurnRight, docparser.TurnLeft}

// The grey page is turned exactly as docparser.Upright turns the image.
func TestTurnMatchesUpright(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 37, 23))
	rand.New(rand.NewSource(1)).Read(img.Pix)
	for _, o := range append([]int{0, 1}, allTurns...) {
		got, want := FromImage(img).turn(o), FromImage(docparser.Upright(img, o))
		if got.W != want.W || got.H != want.H || !slices.Equal(got.Pix, want.Pix) {
			t.Errorf("orientation %d: %dx%d differs from Upright's %dx%d", o, got.W, got.H, want.W, want.H)
		}
	}
}

func TestSampleConf(t *testing.T) {
	line := func(y, w, conf float64, chars int) Line {
		return Line{Box: Box{X1: w, Y0: y, Y1: y + 10}, Conf: conf, Toks: make([]Tok, chars)}
	}
	if c := sampleConf(nil); c != 0 {
		t.Errorf("no lines: %v", c)
	}
	if c := sampleConf([]Line{line(0, 300, 1, 1)}); c != 0 {
		t.Errorf("a rule read as one sure character counts as read: %v", c)
	}
	// Short badly read marks do not count when there are enough long lines.
	page := []Line{line(0, 10, 0.1, 3), line(20, 12, 0.1, 3)}
	for i := range docparser.TurnSample {
		page = append(page, line(float64(40+20*i), 300, 0.9, 30))
	}
	if c := sampleConf(page); c < 0.89 || c > 0.91 {
		t.Errorf("sample of the long lines: %v, want 0.9", c)
	}
}

func TestReadChars(t *testing.T) {
	if n := readChars([]Line{{Conf: 0.9, Toks: make([]Tok, 30)}, {Conf: 0.7, Toks: make([]Tok, 50)}, {Conf: 0.8, Toks: make([]Tok, 4)}}); n != 34 {
		t.Errorf("%d characters, want 34 (the badly read line does not count)", n)
	}
}

func TestBlankPageIsNotTurned(t *testing.T) {
	g := &Gray{W: 200, H: 300, Pix: slices.Repeat([]uint8{255}, 200*300)}
	p := &Parser{m: &Model{}} // no models: a detection would fail
	if turns, err := p.pageTurns(context.Background(), g, &page{}); len(turns) != 0 || err != nil {
		t.Errorf("turns %v, %v", turns, err)
	}
}

func turnTestPage() *Gray {
	return textPage(1200, 900, 90, 120, []string{
		"The warehouse received three shipments", "on Monday morning and sent two of them", "to the northern branch before noon.",
		"All boxes were counted and labelled.", "Nothing was missing from the delivery.", "The driver signed the receipt at noon.",
	})
}

// With the real models: a page scanned sideways or upside down gives the text of the upright page, and an upright
// page is read once, with no further detection.
func TestTurnedPagesAreRead(t *testing.T) {
	m := openTestModel(t)
	dets := 0
	var count func(x []float32, h, w int) ([]float32, int, int, int, error)
	count = func(x []float32, h, w int) ([]float32, int, int, int, error) {
		dets++
		m.detLocal = nil
		defer func() { m.detLocal = count }()
		return m.detectLocal(x, h, w)
	}
	m.detLocal = count
	read := func(p *Parser, g *Gray) string {
		t.Helper()
		md, err := p.ParsePage(context.Background(), g.image())
		if err != nil {
			t.Fatal(err)
		}
		return md
	}
	p, page := &Parser{m: m}, turnTestPage()
	want := read(p, page)
	if len(want) < 150 {
		t.Fatalf("the upright page gave %q", want)
	}
	if dets != 1 {
		t.Errorf("%d detections for an upright page, want 1", dets)
	}
	for _, o := range allTurns {
		if got := read(p, page.turn(o)); got != want {
			t.Errorf("orientation %d:\n%s\nwant\n%s", o, got, want)
		}
	}
	// GLEANN_INDRA_DESKEW=0 keeps the page as given.
	dets = 0
	if got := read(&Parser{m: m, NoDeskew: true}, page.turn(docparser.TurnHalf)); got == want || dets != 1 {
		t.Errorf("with NoDeskew the page was turned (%d detections)", dets)
	}
}

func TestThinLines(t *testing.T) {
	g := &Gray{W: 200, H: 300, Pix: slices.Repeat([]uint8{230}, 200*300)}
	ink := func(b Box) {
		for y := int(b.Y0); y < int(b.Y1); y++ {
			for x := int(b.X0); x < int(b.X1); x++ {
				g.Pix[y*g.W+x] = 40
			}
		}
	}
	stamp, text := Box{X0: 10, Y0: 10, X1: 190, Y1: 20}, Box{X0: 10, Y0: 50, X1: 190, Y1: 150}
	ink(stamp)
	if thinLines(g, []Box{stamp}) {
		t.Error("the only line of a page does not hold its ink")
	}
	ink(text)
	if !thinLines(g, []Box{stamp}) {
		t.Error("a stamp holds the ink of a full page")
	}
	if thinLines(g, []Box{stamp, text}) {
		t.Error("all lines together do not hold the ink")
	}
}

// With the real models: when a stamp along the edge is the only line found on a sideways page, and reads well, the
// text of the page is read all the same.
func TestSidewaysPageWithAStampAlongTheEdge(t *testing.T) {
	m := openTestModel(t)
	p := &Parser{m: m}
	var text []string
	for range 5 {
		text = append(text, "The warehouse received three shipments", "on Monday morning and sent two of them", "to the northern branch before noon.",
			"All boxes were counted and labelled.", "Nothing was missing from the delivery.", "The driver signed the receipt at noon.")
	}
	g := textPage(1240, 1754, 200, 100, text)
	stamp := textPage(1500, 60, 30, 40, []string{"Received 2025/1184 on 12 March 2025, registry number 5531"}).turn(docparser.TurnLeft)
	for y := range stamp.H {
		copy(g.Pix[(y+100)*g.W+40:], stamp.Pix[y*stamp.W:(y+1)*stamp.W])
	}
	// On scans in a common typeface the detector finds no sideways line. It does in this one, so a page that lies on
	// its side is shown to it without the rows below the stamp.
	var det func(x []float32, h, w int) ([]float32, int, int, int, error)
	det = func(x []float32, h, w int) ([]float32, int, int, int, error) {
		if w > h {
			x = slices.Clone(x)
			blank := slices.Min(x) // x is ink
			for i := len(x) / 10; i < len(x); i++ {
				x[i] = blank
			}
		}
		m.detLocal = nil
		defer func() { m.detLocal = det }()
		return m.detectLocal(x, h, w)
	}
	m.detLocal = det
	for _, o := range append([]int{1}, allTurns...) {
		md, err := p.ParsePage(context.Background(), g.turn(o).image())
		if err != nil || !strings.Contains(md, "three shipments") || !strings.Contains(md, "signed the receipt") {
			t.Errorf("orientation %d: %v\n%s", o, err, md)
		}
	}
}

// With the real models: digits read well upside down too, so both sideways turns are compared.
func TestSidewaysPageOfNumbers(t *testing.T) {
	p := &Parser{m: openTestModel(t)}
	page := textPage(1200, 900, 90, 120, []string{
		"1689 6091 8106 9861 6618 1960", "9018 1669 6810 8961 1096 6189", "8619 9106 1968 6901 8196 1069",
		"6198 1809 9681 1906 6089 8916", "1986 6819 8091 9168 1609 6980", "9861 1068 6918 8109 9601 1896",
	})
	want, err := p.ParsePage(context.Background(), page.image())
	if err != nil || !strings.Contains(want, "1689") {
		t.Fatalf("the upright page gave %q, %v", want, err)
	}
	for _, o := range []int{docparser.TurnRight, docparser.TurnLeft} {
		if got, err := p.ParsePage(context.Background(), page.turn(o).image()); err != nil || got != want {
			t.Errorf("orientation %d: %v\n%s\nwant\n%s", o, err, got, want)
		}
	}
}

func (g *Gray) image() image.Image {
	return &image.Gray{Pix: g.Pix, Stride: g.W, Rect: image.Rect(0, 0, g.W, g.H)}
}
