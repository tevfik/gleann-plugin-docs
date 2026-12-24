package httpserver

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/engine"
)

func healthOf(t *testing.T, srv *Server) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, loopbackReq("GET", "/health"))
	var data map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestHealthReportsRealBackends(t *testing.T) {
	srv := newRealServer(t) // empty PATH: no pdftotext, pdftoppm, soffice, anydoc; no VLM, no OCR
	data := healthOf(t, srv)
	backends, _ := data["backends"].(map[string]any)
	if _, stale := backends["markitdown"]; stale {
		t.Error("/health still claims markitdown")
	}
	if _, dup := backends["bitllm.c"]; dup {
		t.Error("/health still reports the duplicate bitllm.c entry")
	}
	for _, name := range []string{"docling-vlm", "onnx-docparser", "pdftotext", "pdftoppm", "libreoffice", "anydoc"} {
		v, ok := backends[name]
		if !ok {
			t.Errorf("backend %q missing from /health", name)
		} else if want := name == "anydoc" && engine.AnyDocEmbedded; v != want {
			t.Errorf("backend %q = %v, want %v in an empty environment", name, v, want)
		}
	}
	missing, _ := data["missing"].([]any)
	var got []string
	for _, m := range missing {
		got = append(got, m.(string))
	}
	for _, want := range []string{".pdf", ".odt", ".doc"} {
		if listed := want == ".pdf" || !engine.AnyDocEmbedded; slices.Contains(got, want) != listed {
			t.Errorf("missing = %v, lists %s = %v, want %v", got, want, !listed, listed)
		}
	}
	if data["status"] != "ok" {
		t.Errorf("status = %v, want ok (the host treats any answer as healthy)", data["status"])
	}
}

// ready is false only when no conversion can run; a missing backend or a bad settings file is shown but serves.
func TestHealthReadyAndConfigError(t *testing.T) {
	srv := newRealServer(t)
	data := healthOf(t, srv)
	if _, has := data["config_error"]; data["ready"] != true || has {
		t.Errorf("ready = %v, config_error = %v", data["ready"], data["config_error"])
	}
	srv.SetConfigError("dpi 10: want 72..600")
	if data = healthOf(t, srv); data["ready"] != true || data["config_error"] != "dpi 10: want 72..600" {
		t.Errorf("ready = %v, config_error = %v", data["ready"], data["config_error"])
	}
	srv.beginDrain()
	if data = healthOf(t, srv); data["ready"] != false {
		t.Errorf("ready while shutting down = %v", data["ready"])
	}
	if data = healthOf(t, New(nil, 8765)); data["ready"] != false {
		t.Errorf("ready without an engine = %v", data["ready"])
	}
}
