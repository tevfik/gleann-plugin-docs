package parser

import (
	"regexp"
	"strconv"
	"strings"
)

// PageMark is the line that starts a PDF page's text when gleann asks for page marks (the request header
// X-Gleann-Page-Marks: 1): the line gleann's own vision path writes, "--- Page N ---". gleann takes each passage's
// page number from it.
func PageMark(n int) string { return "--- Page " + strconv.Itoa(n) + " ---" }

var (
	// pageMarkLine matches a page mark line with its line end.
	pageMarkLine = regexp.MustCompile(`(?m)^--- Page \d+ ---[ \t]*(?:\r?\n|$)`)
	// markLookalike matches every line gleann reads as a page mark, which is more than PageMark writes.
	markLookalike = regexp.MustCompile(`^\s*---\s+Page\s+\d+\s+---\s*$`)
)

// WithoutPageMarks is md without its page mark lines (for the title and the summaries).
func WithoutPageMarks(md string) string { return pageMarkLine.ReplaceAllString(md, "") }

// EscapePageMarks puts a backslash before the dashes of every line of a page's own text that reads like a page mark
// ("\--- Page 7 ---"). Markdown shows the line unchanged, and neither gleann nor WithoutPageMarks takes it for one.
func EscapePageMarks(text string) string {
	if !strings.Contains(text, "Page") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if markLookalike.MatchString(l) {
			lines[i] = strings.Replace(l, "---", `\---`, 1)
		}
	}
	return strings.Join(lines, "\n")
}

// trailingMarks splits lines into the lines before a run of page marks at the end (blank lines around them do not
// count) and those marks, one per paragraph; without marks at the end it returns lines and "".
func trailingMarks(lines []string) ([]string, string) {
	end := len(lines)
	var marks []string
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		if !pageMarkLine.MatchString(lines[i]) {
			break
		}
		marks = append([]string{strings.TrimSpace(lines[i])}, marks...)
		end = i
	}
	return lines[:end], strings.Join(marks, "\n\n")
}
