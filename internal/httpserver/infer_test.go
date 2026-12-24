package httpserver

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/engine"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

const apiKey = "key-for-httpserver-tests"

// remoteServer is the real handler chain over an engine that runs its OCR
// models on the fake inference server (never on ONNX Runtime).
func remoteServer(t *testing.T, fake *oiptest.Server, token string) *Server {
	return remoteServerAt(t, fake.URL, token, "")
}

// remoteServerAt is remoteServer for any server address and infer_fallback value.
func remoteServerAt(t *testing.T, url, token, fallback string) *Server {
	t.Helper()
	home := t.TempDir()
	dict := t.TempDir()
	if err := os.WriteFile(filepath.Join(dict, docparser.LatinDict.File), []byte(oiptest.TestDictionary()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"HOME": home, "USERPROFILE": home, "TMPDIR": t.TempDir(), "PATH": t.TempDir(),
		config.ConfigEnv:           filepath.Join(home, "docs.json"),
		"GLEANN_SOFFICE":           filepath.Join(home, "none"),
		"GLEANN_DOCLING_VLM":       "0",
		"GLEANN_DOCLING_ONNX":      "",
		"GLEANN_DOCLING_FORCE_VLM": "",
		docparser.ModelDirEnv:      dict,
		docparser.LibEnv:           filepath.Join(home, "no-libonnxruntime.so"),
		"GLEANN_DOCPARSER_OFFLINE": "1",
		docparser.InferURLEnv:      url,
		docparser.InferFallbackEnv: fallback,
		docparser.InferTokenEnv:    apiKey,
		"GLEANN_PLUGIN_TOKEN":      token,
		"GLEANN_DOCS_TOKEN":        "",
	} {
		t.Setenv(k, v)
	}
	for _, k := range []string{docparser.InferStagesEnv, docparser.InferTokenFileEnv, docparser.InferAuthHeaderEnv, docparser.InferAllowPlainEnv, docparser.InferBinaryEnv,
		docparser.InferModelLayoutEnv, docparser.InferModelDetEnv, docparser.InferModelRecEnv, docparser.InferTimeoutEnv,
		docparser.InferMaxInflightEnv, docparser.InferMaxResponseEnv} {
		t.Setenv(k, "")
	}
	eng, err := engine.NewEIFDoclingEngine("", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return New(eng, 8765)
}

func scanPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 96, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 96; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 9, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestHealthReportsRemoteInferenceWithoutSecrets(t *testing.T) {
	fake := oiptest.New(t, oiptest.Models())
	srv := remoteServer(t, fake, "plugin-token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, loopbackReq("GET", "/health")) // no token: /health is open
	if w.Code != http.StatusOK {
		t.Fatalf("/health: %d", w.Code)
	}
	raw := w.Body.String()
	for _, bad := range []string{apiKey, fake.URL, strings.TrimPrefix(fake.URL, "http://")} {
		if strings.Contains(raw, bad) {
			t.Errorf("/health leaks %q: %s", bad, raw)
		}
	}
	var data map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	inf, _ := data["inference"].(map[string]any)
	if inf == nil || inf["ready"] != true || inf["wire"] != "json" {
		t.Fatalf("inference = %v", data["inference"])
	}
	stages, _ := inf["stages"].(map[string]any)
	if stages["layout"] != "remote" || stages["det"] != "remote" || stages["rec"] != "remote" {
		t.Errorf("stages = %v", stages)
	}
	if b, _ := data["backends"].(map[string]any); b["remote-inference"] != true || b["onnx-docparser"] != true {
		t.Errorf("backends = %v", data["backends"])
	}
}

func TestOutageAnswers503WithRetryAfterAndNoDocument(t *testing.T) {
	fake := oiptest.New(t, oiptest.Models())
	fake.NotReady.Store(true)
	srv := remoteServer(t, fake, "")
	w := post(t, srv, "scan.png", scanPNG(t))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("got %d (Retry-After %q): %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if strings.Contains(w.Body.String(), apiKey) || strings.Contains(w.Body.String(), `"markdown"`) {
		t.Errorf("body = %s", w.Body)
	}
	if n, _ := strconv.Atoi(w.Header().Get("Retry-After")); n < 5 {
		t.Errorf("Retry-After %q, want at least 5 (the server is probed again after 5 s)", w.Header().Get("Retry-After"))
	}
	h := healthOf(t, srv)
	inf, _ := h["inference"].(map[string]any)
	if inf["ready"] != false || inf["reason"] != "not ready" || h["status"] != "ok" {
		t.Errorf("health = %v", h)
	}
	if b, _ := h["backends"].(map[string]any); b["remote-inference"] != false {
		t.Errorf("backends = %v", b)
	}
}

func TestRemoteConversionOverHTTP(t *testing.T) {
	fake := oiptest.New(t, oiptest.Models())
	srv := remoteServer(t, fake, "")
	w := post(t, srv, "scan.png", scanPNG(t))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), oiptest.Text) {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
}

func TestNoInferenceBlockWithoutAServer(t *testing.T) {
	h := healthOf(t, newRealServer(t))
	if _, ok := h["inference"]; ok {
		t.Error("/health has an inference block without a configured server")
	}
	if b, _ := h["backends"].(map[string]any); b != nil {
		if _, ok := b["remote-inference"]; ok {
			t.Error("backends lists remote-inference without a configured server")
		}
	}
}

func TestSettingsChangesNeedTheAccessToken(t *testing.T) {
	put := func(srv *Server, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/settings", strings.NewReader(body))
		req.Host = "127.0.0.1:8765"
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	fake := oiptest.New(t, oiptest.Models())

	// No token configured: any local process reaches /settings, so the address is read-only.
	open := remoteServer(t, fake, "")
	if w := put(open, "", `{"values":{"infer_url":"https://evil.example"}}`); w.Code != http.StatusForbidden {
		t.Errorf("no token configured: %d %s", w.Code, w.Body)
	}
	if w := put(open, "", `{"values":{"infer_timeout":30}}`); w.Code != http.StatusOK {
		t.Errorf("a setting that moves no data: %d %s", w.Code, w.Body)
	}

	// Token configured: a request that carries it may change the address; one that does not never gets in.
	secured := remoteServer(t, fake, "plugin-token")
	if w := put(secured, "", `{"values":{"infer_url":"https://b.example"}}`); w.Code != http.StatusUnauthorized {
		t.Errorf("without the bearer token: %d", w.Code)
	}
	if w := put(secured, "wrong", `{"values":{"infer_url":"https://b.example"}}`); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong bearer token: %d", w.Code)
	}
	w := put(secured, "plugin-token", `{"values":{"infer_url":"https://b.example","infer_token":"new-key-value"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("with the token: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "new-key-value") {
		t.Error("the response echoes the key")
	}
	if c := config.Load(); c.InferURL != "https://b.example" || c.InferToken != "new-key-value" {
		t.Errorf("config = %+v", c)
	}
}
