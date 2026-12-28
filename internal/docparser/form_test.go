package docparser

import (
	"image"
	"testing"
)

// billLines are the lines of a bill: two boxes side by side, a table and small print.
func billLines() (boxes, table, print []image.Rectangle) {
	for y := 200; y < 320; y += 40 {
		boxes = append(boxes, image.Rect(60, y, 480, y+24), image.Rect(520, y, 940, y+24))
	}
	for y := 400; y < 600; y += 40 {
		table = append(table, image.Rect(60, y, 330, y+24), image.Rect(600, y, 640, y+24), image.Rect(700, y+1, 830, y+25))
	}
	return boxes, table, []image.Rectangle{image.Rect(60, 700, 940, 716), image.Rect(60, 720, 900, 736)}
}

func TestFormParts(t *testing.T) {
	boxes, table, small := billLines()
	var all []image.Rectangle
	all = append(append(append(all, small...), table...), boxes...)
	if !isForm(all) {
		t.Fatal("not a form")
	}
	tables, paragraphs := formParts(all)
	if len(tables) != 1 || len(tables[0]) != len(table) {
		t.Errorf("tables %v", tables)
	}
	sizes := map[int]int{}
	for _, p := range paragraphs {
		sizes[len(p)]++
	}
	if len(paragraphs) != 3 || sizes[3] != 2 || sizes[2] != 1 {
		t.Errorf("paragraphs %v", paragraphs)
	}
	if tables, paragraphs := formParts(nil); tables != nil || len(paragraphs) != 0 {
		t.Error("parts of nothing")
	}
}

func TestIsFormChart(t *testing.T) {
	var labels []image.Rectangle // the numbers at the axes of a chart, a legend and a title
	for i := range 12 {
		labels = append(labels, image.Rect(50, 100+40*i, 90, 120+40*i), image.Rect(100+60*i, 600, 140+60*i, 620))
	}
	labels = append(labels, image.Rect(100, 50, 600, 74), image.Rect(700, 100, 900, 120), image.Rect(700, 130, 900, 150))
	if isForm(labels) || isForm(nil) {
		t.Error("a chart is no form")
	}
}

// The rows of a table with short cells only are text too.
func TestIsFormShortCells(t *testing.T) {
	table := []image.Rectangle{ // "Name | Ali" and so on, as the model finds them
		image.Rect(94, 257, 149, 307), image.Rect(636, 259, 681, 307),
		image.Rect(95, 329, 199, 375), image.Rect(636, 323, 730, 373),
		image.Rect(95, 397, 205, 448), image.Rect(636, 397, 715, 446),
		image.Rect(95, 468, 179, 516), image.Rect(636, 467, 708, 517),
	}
	var panels []image.Rectangle
	if !isForm(table) {
		t.Error("a table with short cells")
	}
	// Two charts side by side: numbers at the left of each and below them.
	for i := range 9 {
		left := 60 // of "9000000"; "0" is short
		if i == 8 {
			left = 140
		}
		panels = append(panels, image.Rect(left, 200+50*i, 150, 220+50*i), image.Rect(left+600, 200+50*i, 750, 220+50*i))
	}
	if isForm(panels) {
		t.Error("two charts are no form")
	}
}

func TestHeadingHeight(t *testing.T) {
	boxes, table, _ := billLines()
	if h := headingHeight(append(boxes, table...)); h != 33 {
		t.Errorf("%d", h)
	}
	if headingHeight(nil) != 0 {
		t.Error("no lines")
	}
}
