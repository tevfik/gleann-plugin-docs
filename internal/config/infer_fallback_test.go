package config

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// infer_fallback is listed, validated, stored as empty for its default, saved under its own key, exported to the
// environment the engine reads and editable over HTTP without the access token (neither value sends a page anywhere).
func TestInferFallbackSetting(t *testing.T) {
	useTemp(t)
	r := Settings()
	var found bool
	for _, f := range r.Fields {
		if f.Key == "infer_fallback" {
			found = true
			if f.Group != "Remote inference" {
				t.Errorf("group %q", f.Group)
			}
		}
	}
	if !found {
		t.Fatal("infer_fallback is not offered")
	}
	if _, ok := NeedsToken["infer_fallback"]; ok {
		t.Error("infer_fallback needs the access token: it only chooses between two local outcomes")
	}
	if err := r.Set(&Config{}, "infer_fallback", "remote"); err == nil {
		t.Error("an unknown mode was accepted")
	}
	c := &Config{}
	if _, errs := r.Update(c, map[string]any{"infer_url": "https://h", "infer_fallback": "error"}); len(errs) > 0 || c.InferFallback != "error" {
		t.Fatalf("error: %q %v", c.InferFallback, errs)
	}
	if _, errs := r.Update(c, map[string]any{"infer_fallback": "local"}); len(errs) > 0 || c.InferFallback != "" {
		t.Fatalf("local is the default and is stored as empty: %q %v", c.InferFallback, errs)
	}

	// The config file key and the environment.
	raw, _ := json.Marshal(&Config{InferURL: "https://h", InferFallback: "error"})
	if !strings.Contains(string(raw), `"infer_fallback":"error"`) {
		t.Errorf("json = %s", raw)
	}
	if got := (&Config{Completed: true, InferURL: "https://h", InferFallback: "error"}).Env()[docparser.InferFallbackEnv]; got != "error" {
		t.Errorf("env = %q", got)
	}
	if _, set := (&Config{Completed: true, InferURL: "https://h"}).Env()[docparser.InferFallbackEnv]; set {
		t.Error("the default is exported")
	}
	if err := (&Config{InferFallback: "never"}).Validate(); err == nil || !strings.Contains(err.Error(), "infer_fallback") {
		t.Errorf("a bad value in the file: %v", err)
	}

	// Saved, loaded, and changed over HTTP with no token configured at all.
	if err := Save(&Config{Completed: true, InferURL: "https://h"}); err != nil {
		t.Fatal(err)
	}
	if w := putJSON(SettingsHandler(nil, nil), `{"values":{"infer_fallback":"error"}}`); w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	if got := Load(); got.InferFallback != "error" {
		t.Errorf("loaded %+v", got)
	}
	if b, _ := os.ReadFile(Path()); !strings.Contains(string(b), `"infer_fallback": "error"`) {
		t.Errorf("file = %s", b)
	}
	if w := putJSON(SettingsHandler(nil, nil), `{"values":{"infer_fallback":"sideways"}}`); w.Code == http.StatusOK {
		t.Error("a bad value over HTTP was accepted")
	}
}

// The mode the settings give is the one the engine's reader parses.
func TestInferFallbackReachesTheEngineSettings(t *testing.T) {
	useTemp(t)
	c := &Config{Completed: true, InferURL: "https://h.example", InferFallback: "error"}
	env := c.Env()
	s, err := docparser.InferSettingsFromEnv(func(k string) string { return env[k] })
	if err != nil || s.Fallback != docparser.FallbackError {
		t.Fatalf("%+v %v", s, err)
	}
}
