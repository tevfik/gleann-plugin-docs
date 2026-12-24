package parser

import (
	"regexp"
	"strconv"
)

// PageMark is the line that starts a PDF page's text when gleann asks for page marks (the request header
// X-Gleann-Page-Marks: 1): the line gleann's own vision path writes, "--- Page N ---". gleann takes each passage's
// page from these lines (metadata "page") and leaves them out of the passages' text. Without the header no mark is
// written, so a gleann that does not know them never shows them in passages.
func PageMark(n int) string { return "--- Page " + strconv.Itoa(n) + " ---" }

// pageMarkLine matches a page mark line with its line end.
var pageMarkLine = regexp.MustCompile(`(?m)^--- Page \d+ ---[ \t]*(?:\r?\n|$)`)

// WithoutPageMarks is md without its page mark lines (for the title and the summaries).
func WithoutPageMarks(md string) string { return pageMarkLine.ReplaceAllString(md, "") }
