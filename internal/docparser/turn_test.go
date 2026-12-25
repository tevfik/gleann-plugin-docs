package docparser

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpright(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	src.Set(0, 0, color.White) // the corner that moves
	for o, want := range map[int]image.Point{1: {0, 0}, 2: {2, 0}, 3: {2, 1}, 4: {0, 1}, 5: {0, 0}, 6: {1, 0}, 7: {1, 2}, 8: {0, 2}} {
		got := Upright(src, o)
		size := image.Pt(3, 2)
		if o >= 5 {
			size = image.Pt(2, 3)
		}
		if got.Bounds().Size() != size {
			t.Errorf("orientation %d: size %v, want %v", o, got.Bounds().Size(), size)
		}
		if r, _, _, _ := got.At(want.X, want.Y).RGBA(); r == 0 {
			t.Errorf("orientation %d: the corner is not at %v", o, want)
		}
	}
}

// A receipt is long: the header band of a sheet would hold several of its lines.
func TestIsFurnitureOnLongImage(t *testing.T) {
	strip := image.Rect(0, 0, 500, 6000)
	if isFurniture(image.Rect(20, 200, 400, 230), strip) || isFurniture(image.Rect(20, 5700, 400, 5730), strip) {
		t.Error("lines of a receipt taken for a running header or footer")
	}
	if !isFurniture(image.Rect(20, 10, 400, 40), strip) {
		t.Error("the top line is no longer in the band")
	}
}

func readsFixture(md string) bool {
	return strings.Contains(NormalizeText(md), NormalizeText("warehouse received three shipments")) && strings.Contains(md, "| --- |")
}

// With the real models: pages scanned sideways or upside down gave nothing or noise.
func TestTurnedPagesAreRead(t *testing.T) {
	p := newTestParser(t, "latin")
	page := loadFixture(t)
	for _, o := range []int{TurnHalf, TurnRight, TurnLeft} {
		md, err := p.ParsePage(context.Background(), Upright(page, o))
		if err != nil || !readsFixture(md) {
			t.Errorf("orientation %d: %v\n%s", o, err, md)
		}
	}
}

// With the real models: a tilt read from a drawing must not spoil a level page.
func TestLevelIsRefusedWhenThePageReadsWorse(t *testing.T) {
	p := newTestParser(t, "latin")
	p.opts.Level = func(img image.Image) image.Image { return Upright(img, TurnHalf) }
	page := loadFixture(t)
	got, err := p.levelled(context.Background(), page)
	if err != nil || got != page {
		t.Errorf("the worse page was taken (%v)", err)
	}
}

// With the real models: the layout model takes a small label for a picture.
func TestTextOnlyInAPictureIsKept(t *testing.T) {
	p := newTestParser(t, "latin")
	f, err := os.Open(filepath.Join("testdata", "label.png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if md, err := p.ParsePage(context.Background(), img); err != nil || strings.TrimSpace(md) != "Tiny label 42" {
		t.Errorf("got %q, %v", md, err)
	}
}

func TestPickTurn(t *testing.T) {
	for _, c := range []struct {
		name               string
		page               float32
		half, right, left  float32
		want, wantAttempts int
	}{
		{"upside down", 0.7, 0.95, 0, 0, TurnHalf, 1},
		{"clockwise", 0.2, 0.3, 0.95, 0, TurnRight, 2},
		{"counter-clockwise", 0, 0, 0.5, 0.95, TurnLeft, 3},
		{"the better of two", 0, 0, 0.65, 0.9, TurnLeft, 3},
		{"no clear step", 0.7, 0.85, 0.85, 0.85, 0, 3},
		{"nothing reads", 0, 0.5, 0.5, 0.5, 0, 3},
	} {
		n := 0
		got, err := PickTurn(c.page, []int{TurnHalf, TurnRight, TurnLeft}, func(o int) (float32, error) {
			n++
			return map[int]float32{TurnHalf: c.half, TurnRight: c.right, TurnLeft: c.left}[o], nil
		})
		if err != nil || got != c.want || n != c.wantAttempts {
			t.Errorf("%s: turn %d after %d attempts (%v), want %d after %d", c.name, got, n, err, c.want, c.wantAttempts)
		}
	}
}
