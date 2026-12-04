package indra

import "testing"

func TestLineThumbs(t *testing.T) {
	// A 100 x 40 page, white, with a black bar 60 wide and 10 high inside a line box of 80 x 10.
	g := &Gray{W: 100, H: 40, Pix: make([]uint8, 100*40)}
	for i := range g.Pix {
		g.Pix[i] = 255
	}
	for y := 15; y < 25; y++ {
		for x := 10; x < 70; x++ {
			g.Pix[y*100+x] = 0
		}
	}
	const th, tw = 12, 48
	lines := []Line{{Box: Box{X0: 10, Y0: 15, X1: 90, Y1: 25}}, {Box: Box{X0: 5, Y0: 5, X1: 5, Y1: 5}}}
	got := lineThumbs(g, lines, th, tw)
	if len(got) != 2*th*tw {
		t.Fatalf("size %d", len(got))
	}
	for _, v := range got {
		if v < 0 || v > 1 {
			t.Fatalf("value %v outside 0..1", v)
		}
	}
	first := got[:th*tw]
	// The crop is 80 x 15 (a quarter line of context above and below, rounded down). Kept at its aspect it would
	// be 64 columns wide, so it is squeezed to 48: the 60 pixel bar then ends at column 36.
	mid := first[(th/2)*tw : (th/2+1)*tw]
	if mid[5] < 0.9 || mid[34] < 0.9 {
		t.Errorf("ink missing inside the bar: %v %v", mid[5], mid[34])
	}
	if mid[40] > 0.1 || mid[tw-1] > 0.1 {
		t.Errorf("ink right of the bar: %v %v", mid[40], mid[tw-1])
	}
	var top float32
	for _, v := range first[:tw] {
		top += v
	}
	if top != 0 {
		t.Errorf("context rows above the line are not blank: %v", top)
	}
	// A short line keeps its aspect: 20 x 15 becomes 16 columns and the rest of the row stays blank.
	short := lineThumbs(g, []Line{{Box: Box{X0: 10, Y0: 15, X1: 30, Y1: 25}}}, th, tw)
	if short[(th/2)*tw+5] < 0.9 {
		t.Errorf("ink missing in the short line: %v", short[(th/2)*tw+5])
	}
	for _, v := range short[(th/2)*tw+20 : (th/2+1)*tw] {
		if v != 0 {
			t.Fatalf("right of a short line is not blank: %v", v)
		}
	}
	for _, v := range got[th*tw:] {
		if v != 0 {
			t.Fatal("an empty box must give a blank thumbnail")
		}
	}
}
