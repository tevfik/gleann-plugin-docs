package parser

import (
	"strings"
	"testing"
)

// Page marks stay in the sections' content (gleann reads them) but are not a title or a summary.
func TestPageMarksNotTitleOrSummary(t *testing.T) {
	md := PageMark(1) + "\n\nInspection report for line 4.\n\n" + PageMark(2) + "\n\nThe pump seals were changed."
	r := ParseDocument(md, "scan.pdf", "pdf", 2)
	doc, sec := r.Nodes[0].Data, r.Nodes[1].Data
	if doc["title"] != "Inspection report for line 4." || strings.Contains(doc["summary"].(string), "Page") {
		t.Errorf("title %q summary %q", doc["title"], doc["summary"])
	}
	if doc["word_count"] != 10 {
		t.Errorf("word_count = %v, want the 10 words without the marks", doc["word_count"])
	}
	if !strings.Contains(sec["content"].(string), "--- Page 2 ---") || strings.Contains(sec["summary"].(string), "--- Page") {
		t.Errorf("section %v", sec)
	}
	if got := WithoutPageMarks("a\n--- Page 12 ---\nb\n--- Page x ---\n"); got != "a\nb\n--- Page x ---\n" {
		t.Errorf("WithoutPageMarks: %q", got)
	}
}
