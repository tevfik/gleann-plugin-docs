package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// screen lays one view out for the terminal. A view that is taller than the
// terminal loses its top lines, and a line that is wider loses its end, so the
// rows scroll with the cursor while the head and the foot stay.
type screen struct {
	width, height int      // 0 = not known yet: nothing is cut
	logo          string   // left out when the rows do not fit below it
	head          string   // title
	rows          []string // each may have several lines
	active        int      // the row under the cursor
	foot          string   // notices and key hints
}

func (s screen) render() string {
	var rows []string
	from, to := 0, 0 // lines of the active row
	for i, r := range s.rows {
		l := lines(r)
		if i == s.active {
			from, to = len(rows), len(rows)+len(l)
		}
		rows = append(rows, l...)
	}
	head, foot := append(lines(s.logo), lines(s.head)...), lines(s.foot)
	if s.height > 0 {
		if len(head)+len(rows)+len(foot) > s.height {
			head = lines(s.head)
		}
		if room := s.height - len(foot); room-len(head) < 5 {
			head = nil // a very low terminal shows the rows
		}
		rows = window(rows, from, to, s.height-len(head)-len(foot))
	}
	return strings.Join(append(append(head, rows...), foot...), "\n")
}

// window returns the part of rows around lines from..to that fits into room
// lines, with a line above and below that says how much is hidden.
func window(rows []string, from, to, room int) []string {
	if len(rows) <= room {
		return rows
	}
	view := max(room-2, 1)
	start := from - max(view-(to-from), 0)/2
	start = max(0, min(start, len(rows)-view))
	out := rows[start : start+view]
	if room < 3 {
		return out
	}
	more := func(arrow string, n int) string {
		if n <= 0 {
			return ""
		}
		return DescStyle.Render(fmt.Sprintf("%s %d more", arrow, n))
	}
	framed := append([]string{more("↑", start)}, out...)
	return append(framed, more("↓", len(rows)-start-view))
}

// lines splits s without the empty line a final newline would give.
func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// wrap renders text in st, broken into lines that fit width (0 = not known).
func wrap(st lipgloss.Style, text string, width int) string {
	if width > 0 {
		st = st.Width(width)
	}
	return st.Render(text)
}

// clip shortens s to width cells (0 = not known), keeping its start.
func clip(s string, width int) string {
	if width <= 0 || lipgloss.Width(s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r)) >= width {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// clipStart shortens s to width cells (0 = not known), keeping its end, where
// the cursor of a text input is.
func clipStart(s string, width int) string {
	if width <= 0 || lipgloss.Width(s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r)) >= width {
		r = r[1:]
	}
	return "…" + string(r)
}
