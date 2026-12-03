package config

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func put(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestTesseractPathIsReadOnlyOverHTTP(t *testing.T) {
	useTemp(t)
	bin := filepath.Join(t.TempDir(), "tesseract")
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	h := SettingsHandler(nil)
	w := put(t, h, `{"values":{"tesseract":"`+filepath.ToSlash(bin)+`"}}`)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "config set tesseract") ||
		!strings.Contains(w.Body.String(), "GLEANN_TESSERACT_BIN") || !strings.Contains(w.Body.String(), Path()) {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	if Load().Tesseract != "" {
		t.Error("the path was saved over HTTP")
	}
	// The same value as saved (a form sends every field back) and other settings go through.
	if err := Save(&Config{Tesseract: bin, Completed: true}); err != nil {
		t.Fatal(err)
	}
	w = put(t, h, `{"values":{"tesseract":"`+filepath.ToSlash(bin)+`","dpi":200}}`)
	if w.Code != http.StatusOK || Load().DPI != 200 {
		t.Fatalf("unchanged path with another setting: %d %s", w.Code, w.Body)
	}
	// GET still shows the field.
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"tesseract"`) {
		t.Errorf("GET lacks the tesseract field: %s", rec.Body)
	}
	// Local routes (config set, the TUI) stay open.
	c := Load()
	other := filepath.Join(t.TempDir(), "t2")
	os.WriteFile(other, nil, 0o755)
	if err := Settings().Set(c, "tesseract", other); err != nil || c.Tesseract != other {
		t.Errorf("config set path: %v", err)
	}
}
