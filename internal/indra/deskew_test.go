package indra

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"math"
	"os"
	"strings"
	"testing"
)

// fixedImage is a deterministic 64 x 48 test pattern.
func fixedImage() *Gray {
	const w, h = 64, 48
	g := &Gray{W: w, H: h, Pix: make([]uint8, w*h)}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			g.Pix[y*w+x] = uint8((x*37 + y*91 + ((x*y)%53)*3) % 256)
		}
	}
	return g
}

// The warp equals cv2.warpAffine(..., INTER_LINEAR) of OpenCV 4.x byte for byte: the digests are OpenCV 4.10.0's on the same
// pattern, with getRotationMatrix2D about the centre, for a constant 0 border and a replicated one.
func TestWarpMatchesOpenCV(t *testing.T) {
	g := fixedImage()
	cases := []struct {
		deg    float64
		border int
		sha    string
	}{
		{3.7, 0, "50b8037b09bb3d061d17316a2657ac2cac471ac7219452f73d474607c9b2637c"},
		{3.7, -1, "f5db92f1632ea07562671d92fecbcb673b75dc03d9b5e0f74a5af84e658accbe"},
		{-12.3, 0, "0a265cbbb8c5856d381c99c1dd78337dec35f1a01e68cf957b9651f6e589d86c"},
		{-12.3, -1, "7b93ea3c0f64fd354db8736385993619bb1e56a39adccdaf8dca2585325429ab"},
		{0.4, 0, "eb2cf1a1ebbb071887b2632f6dc70e55b645c5c2c4853d6cb94c2d62443f16d3"},
		{0.4, -1, "1e0a306d83034de7ddeaa0ab2c05c423aef6ff155dbcae3c2c327a651e464d45"},
	}
	for _, c := range cases {
		out := g.warp(rotationMatrix(float64(g.W)/2, float64(g.H)/2, c.deg), c.border)
		sum := sha256.Sum256(out.Pix)
		if got := hex.EncodeToString(sum[:]); got != c.sha {
			t.Errorf("rotate %.1f border %d: digest %s, OpenCV %s", c.deg, c.border, got, c.sha)
		}
	}
}

func TestSkewOnSyntheticPages(t *testing.T) {
	level := textPage(1200, 800, 60, 90, append(pageLines, pageLines...))
	for _, deg := range []float64{0, 0.7, -1.7, 3.2, -6.4, 12, -20} {
		page := level
		if deg != 0 {
			page = RotatePage(level, deg)
		}
		got := EstimateSkew(page)
		if math.Abs(got+deg) > 0.35 {
			t.Errorf("page turned %.1f deg: skew %.2f, want %.2f", deg, got, -deg)
		}
		if deg != 0 {
			// turning back by the estimate makes the rows level again
			if back := EstimateSkew(RotatePage(page, got)); math.Abs(back) > 0.35 {
				t.Errorf("page turned %.1f deg: still %.2f after the correction", deg, back)
			}
		}
	}
}

func TestSkewBlankPage(t *testing.T) {
	g := &Gray{W: 300, H: 200, Pix: make([]uint8, 300*200)}
	for i := range g.Pix {
		g.Pix[i] = 255
	}
	if a := EstimateSkew(g); a != 0 {
		t.Errorf("blank page: skew %v", a)
	}
}

// The parallel search gives the scores of scoring one angle at a time.
func TestSharpnessAllMatchesSerial(t *testing.T) {
	ink := inkThumb(RotatePage(textPage(900, 600, 40, 60, pageLines), 2), 300)
	angles := arange(-4, 4, 0.5)
	got := sharpnessAll(ink, angles)
	for i, a := range angles {
		if want := rowSharpness(ink, a); got[i] != want {
			t.Errorf("angle %.1f: %v, serial %v", a, got[i], want)
		}
	}
}

func TestUnrotateBox(t *testing.T) {
	const w, h = 400, 300
	box := [4]float64{100, 100, 200, 130}
	// the box's centre turned with the page comes back to the original centre
	m := rotationMatrix(w/2, h/2, 5)
	cx, cy := 150.0, 115.0
	rx, ry := m[0]*cx+m[1]*cy+m[2], m[3]*cx+m[4]*cy+m[5]
	r := unrotateBox([4]float64{rx - 50, ry - 15, rx + 50, ry + 15}, 5, w, h)
	if mx, my := (r[0]+r[2])/2, (r[1]+r[3])/2; math.Abs(mx-cx) > 0.01 || math.Abs(my-cy) > 0.01 {
		t.Errorf("centre (%.2f, %.2f), want (%.0f, %.0f)", mx, my, cx, cy)
	}
	if r[0] > box[0] || r[2] < box[2] {
		t.Errorf("the bounding box %v must contain the original %v", r, box)
	}
	if c := unrotateBox([4]float64{-50, -50, 900, 900}, 3, w, h); c[0] != 0 || c[1] != 0 || c[2] != w || c[3] != h {
		t.Errorf("not clipped to the page: %v", c)
	}
}

// Skew estimation and the page turn together read a tilted page like the level one.
func TestPipelineDeskewedPage(t *testing.T) {
	m := openTestModel(t)
	g := textPage(1200, 600, 60, 90, pageLines)
	tilted := RotatePage(g, 2.5)
	a := EstimateSkew(tilted)
	if math.Abs(a+2.5) > 0.3 {
		t.Fatalf("skew %.2f, want about -2.5", a)
	}
	level := RotatePage(tilted, a)
	boxes, err := m.Detect(level)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := m.Recognize(level, boxes)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != len(pageLines) {
		t.Fatalf("%d lines after the turn, want %d", len(lines), len(pageLines))
	}
	var edits, chars int
	for i, l := range lines {
		edits += lev([]rune(l.Text), []rune(pageLines[i]))
		chars += len(pageLines[i])
	}
	if cer := float64(edits) / float64(chars); cer > 0.08 {
		t.Errorf("CER %.3f after deskew: %q", cer, texts(lines))
	}
}

// ParsePage levels a tilted page by default and reads it; with NoDeskew the tilt stays.
func TestParserDeskew(t *testing.T) {
	m := openTestModel(t)
	m.Close()
	p, err := NewParser(os.Getenv(ModelDirEnv), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	tilted := toImage(RotatePage(textPage(1200, 600, 60, 90, pageLines), 3))
	md, err := p.ParsePage(context.Background(), tilted)
	if err != nil {
		t.Fatal(err)
	}
	// the paragraph builder joins the three lines: compare the words
	want, got := strings.Join(pageLines, " "), strings.Join(strings.Fields(md), " ")
	if cer := float64(lev([]rune(got), []rune(want))) / float64(len(want)); cer > 0.08 {
		t.Errorf("CER %.3f on a page tilted 3 degrees: %q", cer, md)
	}
}

func toImage(g *Gray) image.Image {
	img := image.NewGray(image.Rect(0, 0, g.W, g.H))
	copy(img.Pix, g.Pix)
	return img
}
