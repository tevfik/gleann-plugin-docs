package docparser

import (
	"image"
	"slices"
	"sort"
)

// The layout model takes the boxes and tables of a bill, a form or an official
// letter for one figure. The text of a figure is not read, because the labels of a
// chart are noise, and so such a scan lost all but its small print.

const (
	formMinLines = 5   // lines of text that a form has at least
	formShare    = 0.4 // how many of the lines in it are such lines
	formLine     = 8   // a line of text is this many times as wide as high (about 15 letters)
)

// isForm reports whether the lines found in a figure are text and not the labels of
// a chart or a drawing.
func isForm(lines []image.Rectangle) bool {
	return isText(lines) || isTable(lines)
}

func isText(lines []image.Rectangle) bool {
	text := 0
	for _, l := range lines {
		if l.Dx() >= formLine*l.Dy() {
			text++
		}
	}
	return text >= formMinLines && float64(text) >= formShare*float64(len(lines))
}

// isTable finds the tables whose cells are all short ("Due date | 15.11.2026"). The
// numbers at the axes of two charts side by side stand in rows and columns as well,
// but they end at the axis, where the names in a table begin at the same place and
// differ in length.
func isTable(lines []image.Rectangle) bool {
	tables, _ := formParts(lines)
	cells := 0
	for _, t := range tables {
		if hasNames(lineRows(t)) {
			cells += len(t)
		}
	}
	return cells > 0 && 2*cells >= len(lines)
}

// hasNames reports whether the first cells of the rows are names and not numbers.
func hasNames(rows [][]image.Rectangle) bool {
	first := rows[0][0]
	minLeft, maxLeft, minRight, maxRight := first.Min.X, first.Min.X, first.Max.X, first.Max.X
	for _, r := range rows {
		minLeft, maxLeft = min(minLeft, r[0].Min.X), max(maxLeft, r[0].Min.X)
		minRight, maxRight = min(minRight, r[0].Max.X), max(maxRight, r[0].Max.X)
	}
	off := first.Dy() / 2
	return maxLeft-minLeft <= off && maxRight-minRight > off
}

// formParts splits the lines of a form into tables and paragraphs.
func formParts(lines []image.Rectangle) (tables, paragraphs [][]image.Rectangle) {
	rows := lineRows(lines)
	var rest []image.Rectangle
	for from := 0; from < len(rows); {
		to := from + 1
		if isTableRow(rows[from]) {
			for to < len(rows) && isTableRow(rows[to]) && sameColumns(rows[to-1], rows[to]) {
				to++
			}
		}
		if to-from >= 3 {
			tables = append(tables, slices.Concat(rows[from:to]...))
		} else {
			to = from + 1
			rest = append(rest, rows[from]...)
		}
		from = to
	}
	return tables, groupLines(rest)
}

// lineRows puts lines at the same height into rows, from left to right.
func lineRows(lines []image.Rectangle) (rows [][]image.Rectangle) {
	sorted := slices.Clone(lines)
	sort.SliceStable(sorted, func(i, j int) bool { return centerY(sorted[i]) < centerY(sorted[j]) })
	for _, l := range sorted {
		if n := len(rows); n > 0 {
			if first := rows[n-1][0]; abs(centerY(l)-centerY(first)) <= min(l.Dy(), first.Dy())/2 {
				rows[n-1] = append(rows[n-1], l)
				continue
			}
		}
		rows = append(rows, []image.Rectangle{l})
	}
	for _, r := range rows {
		sort.SliceStable(r, func(i, j int) bool { return r[i].Min.X < r[j].Min.X })
	}
	return rows
}

// isTableRow tells the cells of a table from the lines of two boxes side by side:
// those fill most of the space up to the next one.
func isTableRow(row []image.Rectangle) bool {
	if len(row) < 2 {
		return false
	}
	for i := range row[1:] {
		if width := row[i+1].Min.X - row[i].Min.X; float64(row[i].Dx()) < 0.7*float64(width) {
			return true
		}
	}
	return false
}

// sameColumns reports whether the cells of two rows stand below each other, at their
// left or their right side.
func sameColumns(a, b []image.Rectangle) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		off := max(a[i].Dy(), b[i].Dy())
		if abs(a[i].Min.X-b[i].Min.X) > off && abs(a[i].Max.X-b[i].Max.X) > off {
			return false
		}
	}
	return true
}
