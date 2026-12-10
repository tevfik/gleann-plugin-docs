package engine

import (
	"context"
	"image"
	"reflect"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
)

// Both ONNX page parsers read the pictures of digital pages; the Tesseract runner does not.
var (
	_ regionReader = (*docparser.Parser)(nil)
	_ regionReader = (*indra.Parser)(nil)
)

// regionStub is a page parser with layout blocks and a fixed text per region.
type regionStub struct {
	blocks []docparser.BoundingBox
	text   map[image.Rectangle]string
	reads  int
}

func (s *regionStub) ParsePage(context.Context, image.Image) (string, error) { return "", nil }
func (s *regionStub) TableBoxes(context.Context, image.Image) ([]image.Rectangle, error) {
	return nil, nil
}
func (s *regionStub) Close() error { return nil }
func (s *regionStub) LayoutBlocks(image.Image) ([]docparser.BoundingBox, error) {
	return s.blocks, nil
}
func (s *regionStub) ReadRegion(_ context.Context, _ image.Image, r image.Rectangle) (string, error) {
	s.reads++
	return s.text[r], nil
}

// Only regions without a text-layer word are read; specks and text the page already has are left out.
func TestPictureTextsReadsRegionsWithoutTextLayerWords(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 1000, 1000)) // scale 2: page 500 x 500 points
	bp := bboxPage{Width: 500, Height: 500, Blocks: []bboxBlock{{Lines: []bboxLine{{Words: []bboxWord{
		{XMin: 10, YMin: 10, XMax: 40, YMax: 20, Text: "Caption"},
	}}}}}}
	words := image.Rect(0, 0, 200, 100)     // holds the word "Caption" (centre 50,30 in pixels)
	chart := image.Rect(100, 200, 600, 600) // a chart: no text-layer word
	dup := image.Rect(100, 700, 600, 900)   // OCR text already on the page
	speck := image.Rect(900, 900, 910, 910) // under the minimum area
	s := &regionStub{
		blocks: []docparser.BoundingBox{{Rect: words}, {Rect: chart}, {Rect: dup}, {Rect: speck}},
		text:   map[image.Rectangle]string{words: "Caption", chart: "Jan 12 Feb 15", dup: "caption", speck: "x"},
	}
	got := pictureTexts(context.Background(), s, img, bp, 2, "Caption")
	if want := []string{"Jan 12 Feb 15"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if s.reads != 2 {
		t.Errorf("read %d regions, want 2 (chart and dup)", s.reads)
	}
}

// A page parser without layout blocks (Tesseract) yields no picture text.
func TestPictureTextsNeedsARegionReader(t *testing.T) {
	var p pageParser = struct{ pageParser }{}
	if got := pictureTexts(context.Background(), p, image.NewGray(image.Rect(0, 0, 10, 10)), bboxPage{Width: 10}, 1, ""); got != nil {
		t.Errorf("got %q", got)
	}
}
