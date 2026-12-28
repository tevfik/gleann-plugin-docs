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

func TestHeadingHeight(t *testing.T) {
	boxes, table, _ := billLines()
	if h := headingHeight(append(boxes, table...)); h != 33 {
		t.Errorf("%d", h)
	}
	if headingHeight(nil) != 0 {
		t.Error("no lines")
	}
}
