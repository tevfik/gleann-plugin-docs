package httpserver

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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
