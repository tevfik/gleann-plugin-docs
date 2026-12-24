package parser

import (
	"encoding/json"
	"strings"
	"testing"
)

// Page marks stay in the sections' content (gleann reads them) but are not a title or a summary.
func TestPageMarksNotTitleOrSummary(t *testing.T) {
	md := PageMark(1) + "\n\nInspection report for line 4.\n\n" + PageMark(2) + "\n\nThe pump seals were changed."
	r := ParseMarkedDocument(md, "scan.pdf", "pdf", 2)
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

func sections(r *PluginResult) (secs []map[string]any) {
	for _, n := range r.Nodes {
		if n.Type == "Section" {
			secs = append(secs, n.Data)
		}
	}
	return secs
}

// A mark right before a heading belongs to the section that starts on that page, not to the end of the one before,
// and the first page's mark is no section of its own.
func TestPageMarkGoesWithItsHeading(t *testing.T) {
	md := strings.Join([]string{
		PageMark(1), "# 1 Introduction", "Text of page one.",
		PageMark(2), "# 2 Methods", "## 2.1 Setup", "Text of page two.",
		PageMark(3), "A running line.", "## 2.2 Data", "Text of page three.",
		PageMark(4), "Text of page four.",
	}, "\n\n")
	r := ParseMarkedDocument(md, "a.pdf", "pdf", 4)
	want := [][2]string{
		{"1 Introduction", "--- Page 1 ---\n\nText of page one."},
		{"2 Methods", "--- Page 2 ---"},
		{"2.1 Setup", "Text of page two.\n\n--- Page 3 ---\n\nA running line."},
		{"2.2 Data", "Text of page three.\n\n--- Page 4 ---\n\nText of page four."},
	}
	secs := sections(r)
	if len(secs) != len(want) {
		t.Fatalf("%d sections, want %d: %v", len(secs), len(want), secs)
	}
	for i, w := range want {
		if secs[i]["heading"] != w[0] || secs[i]["content"] != w[1] {
			t.Errorf("section %d: %q %q, want %q %q", i, secs[i]["heading"], secs[i]["content"], w[0], w[1])
		}
	}
	if len(r.Edges) != 4 || !r.PageMarks || r.Markdown != md {
		t.Errorf("edges %v, page_marks %v, markdown changed: %v", r.Edges, r.PageMarks, r.Markdown != md)
	}
	// Text before the first heading keeps its section and its mark.
	r = ParseMarkedDocument(PageMark(1)+"\n\nTitle page\n\n"+PageMark(2)+"\n\n# One\n\nx", "a.pdf", "pdf", 2)
	if secs = sections(r); len(secs) != 2 || secs[0]["content"] != "--- Page 1 ---\n\nTitle page" || secs[1]["content"] != "--- Page 2 ---\n\nx" {
		t.Errorf("title page: %v", secs)
	}
}

// Without marks of the plugin a line that reads like one is text: it stays in the title, the summary and the count.
func TestLookalikeOfAPageMarkIsText(t *testing.T) {
	r := ParseDocument("--- Page 7 ---\n\nThe form follows.", "a.docx", "docx", 1)
	doc := r.Nodes[0].Data
	if doc["title"] != "--- Page 7 ---" || doc["summary"] != "--- Page 7 ---" || doc["word_count"] != 7 || r.PageMarks {
		t.Errorf("document %v, page_marks %v", doc, r.PageMarks)
	}
	if out, _ := json.Marshal(r); strings.Contains(string(out), "page_marks") {
		t.Errorf("page_marks in the answer: %s", out)
	}
}

func TestEscapePageMarks(t *testing.T) {
	for in, want := range map[string]string{
		"a\n--- Page 7 ---\nb":     "a\n\\--- Page 7 ---\nb",
		"  ---  Page  12  ---  \r": "  \\---  Page  12  ---  \r",
		"\f--- Page 1 ---":         "\f\\--- Page 1 ---",
		"see --- Page 7 --- here":  "see --- Page 7 --- here",
		"--- Page seven ---":       "--- Page seven ---",
		"---":                      "---",
	} {
		if got := EscapePageMarks(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		if got := EscapePageMarks(in); WithoutPageMarks(got) != got {
			t.Errorf("%q still reads like a mark", got)
		}
	}
}

// The summary is the first text of the document, also when it follows its heading without a blank line.
func TestSummaryOfTextRightUnderItsHeading(t *testing.T) {
	for md, want := range map[string]string{
		"# Report\nThe pump was tested.\n\nLater text.": "The pump was tested.",
		"# Report\n## Scope\n\nThe pump was tested.":    "The pump was tested.",
		"# Report\n\nThe pump was tested.":              "The pump was tested.",
		"# Report":                                      "",
	} {
		if got := ParseDocument(md, "a.md", "md", 1).Nodes[0].Data["summary"]; got != want {
			t.Errorf("%q: summary %q, want %q", md, got, want)
		}
	}
}

func TestFormatOf(t *testing.T) {
	for name, want := range map[string]string{"/x/Report.PDF": "pdf", "a.tar.docx": "docx", "none": ""} {
		if got := FormatOf(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}
