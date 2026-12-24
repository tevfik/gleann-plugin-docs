package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/engine"
)

// marksEngine converts to a text that says whether the request asked for page marks.
type marksEngine struct{ mockEngine }

func (m *marksEngine) Convert(ctx context.Context, _ string) (string, int, error) {
	if engine.PageMarksWanted(ctx) {
		return "--- Page 1 ---\n\nmarks were asked for", 1, nil
	}
	return "no marks were asked for", 1, nil
}

// gleann asks for page marks with X-Gleann-Page-Marks: 1; any other request converts without them.
func TestConvertPageMarksHeader(t *testing.T) {
	srv := New(&marksEngine{mockEngine{available: true, name: "docling-eif"}}, 8765)
	convert := func(header string) string {
		body := &bytes.Buffer{}
		w := multipart.NewWriter(body)
		part, _ := w.CreateFormFile("file", "scan.pdf")
		_, _ = part.Write([]byte("%PDF-1.4"))
		_ = w.Close()
		req := httptest.NewRequest("POST", "/convert", body)
		req.Header.Set("Content-Type", w.FormDataContentType())
		if header != "" {
			req.Header.Set(PageMarksHeader, header)
		}
		rec := httptest.NewRecorder()
		srv.handleConvert(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if got := convert("1"); !strings.Contains(got, "marks were asked for") || strings.Contains(got, "no marks") {
		t.Errorf("with the header: %s", got)
	}
	for _, h := range []string{"", "0"} {
		if got := convert(h); !strings.Contains(got, "no marks were asked for") {
			t.Errorf("header %q: %s", h, got)
		}
	}
}

// onePagePDF is a small PDF with one line per string.
func onePagePDF(lines ...string) []byte {
	var c strings.Builder
	c.WriteString("BT /F1 12 Tf 14 TL 72 700 Td\n")
	for _, l := range lines {
		fmt.Fprintf(&c, "(%s) Tj T*\n", l)
	}
	c.WriteString("ET\n")
	return fmt.Appendf(nil, "%%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Count 1/Kids[4 0 R]>>endobj\n"+
		"3 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj\n"+
		"4 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Resources<</Font<</F1 3 0 R>>>>/Contents 5 0 R>>endobj\n"+
		"5 0 obj<</Length %d>>stream\n%sendstream endobj\ntrailer<</Root 1 0 R>>\n%%%%EOF\n", c.Len(), c.String())
}

// The answer says page_marks only when the plugin wrote marks; a line of the document that reads like one is text.
func TestPageMarksFieldInTheAnswer(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip(err)
	}
	path := os.Getenv("PATH")
	eng := isolatedEngine(t)
	t.Setenv("PATH", path)
	srv := New(eng, 8765)
	docx := zipBytes(t, map[string][]byte{"word/document.xml": []byte(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` +
		`<w:p><w:r><w:t>--- Page 7 ---</w:t></w:r></w:p><w:p><w:r><w:t>The form follows.</w:t></w:r></w:p></w:body></w:document>`)})
	pdf := onePagePDF("The old report had this line:", "--- Page 7 ---") // last: poppler joins a line that ends in a hyphen with the next
	for _, c := range []struct {
		name, header string
		data         []byte
		marks        any
		has          string
	}{
		{"a.pdf", "1", pdf, true, "\n\\--- Page 7 ---"},
		{"a.pdf", "", pdf, nil, "\n--- Page 7 ---"},
		{"a.docx", "1", docx, nil, "--- Page 7 ---\n"},
		{"a.docx", "", docx, nil, "--- Page 7 ---\n"},
	} {
		req := uploadRequest(t, c.name, c.data)
		if c.header != "" {
			req.Header.Set(PageMarksHeader, c.header)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		var res struct {
			PageMarks any              `json:"page_marks"`
			Markdown  string           `json:"markdown"`
			Nodes     []map[string]any `json:"nodes"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %v %s", c.name, w.Code, err, w.Body)
		}
		if res.PageMarks != c.marks || !strings.Contains(res.Markdown, c.has) {
			t.Errorf("%s, header %q: page_marks %v, markdown %q", c.name, c.header, res.PageMarks, res.Markdown)
		}
		if strings.HasSuffix(c.name, "docx") && (res.Nodes[0]["title"] != "--- Page 7 ---" || res.Nodes[0]["word_count"] != 7.0) {
			t.Errorf("%s, header %q: %v", c.name, c.header, res.Nodes[0])
		}
	}
}
