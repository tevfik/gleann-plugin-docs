package indra

import (
	"context"
	"image"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// A line with words of the text layer is not read again; a line that is only drawn is.
func TestReadWithLayerReadsOnlyTheLinesWithoutWords(t *testing.T) {
	g := newRig(t, rigOpts{})
	g.probe(t)
	crops := func() int { return g.srv.Count("POST", "/indra_rec/infer") }
	p := &Parser{m: g.m, NoDeskew: true}
	img := levelPage() // three lines, at rows 60, 160 and 260
	words := []docparser.LayerWord{
		{Text: "yaz", X0: 42, Y0: 62, X1: 90, Y1: 82}, {Text: "metin", X0: 100, Y0: 62, X1: 180, Y1: 82},
		{Text: "son", X0: 42, Y0: 262, X1: 90, Y1: 282},
	}
	if err := p.ReadWithLayer(context.Background(), img, words); err != nil {
		t.Fatal(err)
	}
	if n := crops(); n != 1 {
		t.Errorf("the recogniser read %d lines, want 1", n)
	}
	got, err := p.ReadRegion(context.Background(), img, image.Rect(0, 0, 640, 480))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"yaz", "metin", lineTexts[2], "son"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing in %q", want, got)
		}
	}
	if n := crops(); n != 1 {
		t.Errorf("the page was read again (%d lines)", n)
	}
}

func TestLayerLinesTexts(t *testing.T) {
	m := &Model{chars: strings.Split(" ABCEKLTabcdeghiklmnoprstuvyzçöüğışİ?", "")}
	box := []Box{{X0: 0, Y0: 0, X1: 400, Y1: 20}, {X0: 0, Y0: 30, X1: 400, Y1: 50}}
	w := func(s string, x0, x1, y float64) docparser.LayerWord {
		return docparser.LayerWord{Text: s, X0: x0, X1: x1, Y0: y, Y1: y + 18}
	}
	for _, tc := range []struct {
		name  string
		words []docparser.LayerWord
		want  string
	}{
		{"from left to right", []docparser.LayerWord{w("kelime", 60, 120, 1), w("iki", 10, 50, 1)}, "iki kelime"},
		{"letter and mark", []docparser.LayerWord{w("yag\u0306ıs\u0327", 10, 60, 1)}, "yağış"},
		{"small capitals", []docparser.LayerWord{w("T", 10, 20, 1), w("EK", 20.5, 40, 1)}, "TEK"},
		{"unknown character", []docparser.LayerWord{w("a∀b", 10, 40, 1)}, "a?b"},
		{"no word", []docparser.LayerWord{w("a", 10, 20, 100)}, ""},
	} {
		if got := m.layerLines(box, tc.words); got[0].Text != tc.want || got[1].Text != "" {
			t.Errorf("%s: %q and %q, want %q and nothing", tc.name, got[0].Text, got[1].Text, tc.want)
		}
	}
}
