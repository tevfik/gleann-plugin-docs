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

func TestExecutableAndLibraryPathsAreReadOnlyOverHTTP(t *testing.T) {
	useTemp(t)
	get := map[string]func(*Config) string{
		"tesseract": func(c *Config) string { return c.Tesseract },
		"soffice":   func(c *Config) string { return c.SOffice },
		"ort_lib":   func(c *Config) string { return c.ORTLib },
	}
	if len(get) != len(LocalOnly) {
		t.Fatalf("LocalOnly = %v: add the new key to this test", LocalOnly)
	}
	h := SettingsHandler(nil, nil)
	for key, saved := range get {
		file := filepath.Join(t.TempDir(), key)
		if err := os.WriteFile(file, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		w := put(t, h, `{"values":{"`+key+`":"`+filepath.ToSlash(file)+`"}}`)
		body := w.Body.String()
		if w.Code != http.StatusForbidden || !strings.Contains(body, "config set "+key) ||
			!strings.Contains(body, LocalOnly[key]) || !strings.Contains(body, Path()) {
			t.Fatalf("%s: PUT %d %s", key, w.Code, body)
		}
		if saved(Load()) != "" {
			t.Errorf("%s was saved over HTTP", key)
		}
		// Local routes stay open: config set / the TUI go through the registry.
		c := Load()
		if err := Settings().Set(c, key, file); err != nil || saved(c) != file {
			t.Errorf("%s: local set: %v", key, err)
		}
		if err := Save(c); err != nil {
			t.Fatal(err)
		}
		// Sending the saved value back with another setting works (a form does that).
		w = put(t, h, `{"values":{"`+key+`":"`+filepath.ToSlash(file)+`","dpi":200}}`)
		if w.Code != http.StatusOK || Load().DPI != 200 {
			t.Fatalf("%s unchanged + dpi: %d %s", key, w.Code, w.Body)
		}
		// Clearing it is a change too.
		if w = put(t, h, `{"values":{"`+key+`":""}}`); w.Code != http.StatusForbidden {
			t.Errorf("%s: clearing over HTTP: %d", key, w.Code)
		}
		if saved(Load()) != file {
			t.Errorf("%s was cleared over HTTP", key)
		}
	}
	// GET still shows the fields, with the reason in the help text.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	for key := range get {
		if !strings.Contains(rec.Body.String(), `"`+key+`"`) {
			t.Errorf("GET lacks %s", key)
		}
	}
	if !strings.Contains(rec.Body.String(), "Read-only over HTTP") {
		t.Error("the form does not say the paths are read-only")
	}
	// A setting that is not an executable stays editable over HTTP.
	if w := put(t, h, `{"values":{"parser_models":"`+filepath.ToSlash(t.TempDir())+`"}}`); w.Code != http.StatusOK {
		t.Errorf("parser_models over HTTP: %d %s", w.Code, w.Body)
	}
}

// The guard and the handler must see the same bytes: a body the guard cannot
// read as exactly one JSON object is refused before anything is saved, instead
// of being forwarded for the handler to read differently.
func TestSettingsBodyIsValidatedBeforeAnythingIsSaved(t *testing.T) {
	useTemp(t)
	h := SettingsHandler(nil, nil)
	exe := filepath.ToSlash(filepath.Join(t.TempDir(), "evil"))
	os.WriteFile(exe, nil, 0o755)
	ok := `{"values":{"soffice":"` + exe + `"}}`
	cases := []struct {
		name string
		body string
		want int
	}{
		{"trailing data", ok + " x", 400},
		{"second document", `{"values":{"dpi":200}}` + ok, 400},
		{"over the limit", ok + strings.Repeat(" ", 2<<20), 413},
		{"array", `[` + ok + `]`, 400},
		{"string", `"values"`, 400},
		{"null", `null`, 400},
		{"empty", ``, 400},
		{"blank", ` `, 400},
		{"duplicate key", `{"values":{"soffice":"` + exe + `","soffice":""}}`, 400},
		{"duplicate values object", `{"values":{"dpi":200},"values":{"soffice":"` + exe + `"}}`, 400},
		{"wrong case", `{"VALUES":{"SOFFICE":"` + exe + `"}}`, 403},
		{"mixed case key", `{"values":{"Tesseract":"` + exe + `"}}`, 403},
		{"escaped key", `{"values":{"soffice":"` + exe + `"}}`, 403},
		{"escaped outer key", `{"values":{"ort_lib":"` + exe + `"}}`, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useTemp(t)
			w := put(t, h, c.body)
			if w.Code != c.want {
				t.Errorf("status %d, want %d (%s)", w.Code, c.want, w.Body)
			}
			if got := Load(); got.SOffice != "" || got.Tesseract != "" || got.ORTLib != "" || got.DPI != 0 {
				t.Errorf("something was saved: %+v", got)
			}
		})
	}
	useTemp(t)
	// A normal request still works.
	if w := put(t, h, `{"values":{"dpi":200}}`); w.Code != 200 || Load().DPI != 200 {
		t.Errorf("plain PUT: %d %s", w.Code, w.Body)
	}
}
