package indra

import (
	"math"
	"testing"
)

func TestCTCDecode(t *testing.T) {
	// 3 classes (blank, a, b); steps a a blank a b b read "a", "a", "b": a repeat is dropped unless a blank separates it
	rows := [][]float32{
		{0, 4, 0}, // a
		{0, 4, 0}, // a (repeat, dropped)
		{4, 0, 0}, // blank
		{0, 4, 0}, // a (new)
		{0, 0, 2}, // b
		{0, 0, 2}, // b (repeat)
	}
	var flat []float32
	for _, r := range rows {
		flat = append(flat, r...)
	}
	kept, at, conf := ctcDecode(flat, 3)
	if len(kept) != 3 || kept[0] != 1 || kept[1] != 1 || kept[2] != 2 {
		t.Fatalf("kept %v", kept)
	}
	if at[0] != 0 || at[1] != 3 || at[2] != 4 {
		t.Errorf("steps %v", at)
	}
	pa := math.Exp(4) / (math.Exp(4) + 2)
	pb := math.Exp(2) / (math.Exp(2) + 2)
	if want := (2*pa + pb) / 3; math.Abs(conf-want) > 1e-6 {
		t.Errorf("confidence %.6f, want the softmax peak mean %.6f", conf, want)
	}
	if k, _, c := ctcDecode([]float32{5, 0, 0, 5, 0, 0}, 3); len(k) != 0 || c != 0 {
		t.Errorf("all blank: %v %v", k, c)
	}
}
