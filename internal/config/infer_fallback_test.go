package config

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

// With a stage on the server and fallback local the config knows which local files an outage needs and whether they
// are installed; with error, or with nothing remote, there is nothing to report.
func TestLocalFallbackFollowsTheSettingsAndTheDisk(t *testing.T) {
	useTemp(t)
	models := t.TempDir()
	t.Setenv("GLEANN_DOCPARSER_MODELS", models)
	t.Setenv("GLEANN_INDRA_MODELS", t.TempDir())
	t.Setenv(docparser.LibEnv, filepath.Join(t.TempDir(), "libonnxruntime.so"))
	for _, k := range []string{docparser.InferURLEnv, docparser.InferStagesEnv, docparser.InferFallbackEnv} {
		t.Setenv(k, "")
		os.Unsetenv(k) // an empty variable would win over the config
	}
	remote := &Config{InferURL: "https://a.example", InferStages: "det,rec"}
	if got := (&Config{}).LocalFallback(); got != nil {
		t.Errorf("nothing remote: %+v", got)
	}
	if got := (&Config{InferURL: "https://a.example", InferStages: "det,rec", InferFallback: "error"}).LocalFallback(); got != nil {
		t.Errorf("error mode: %+v", got)
	}
	if got := (&Config{Engine: EngineTesseract, InferURL: "https://a.example"}).LocalFallback(); got != nil {
		t.Errorf("tesseract: %+v", got)
	}
	f := remote.LocalFallback()
	if f == nil || f.Ready() || f.Indra || len(f.Specs) != 2 || strings.Join(f.Missing, ",") != "ppocrv5_mobile_det.onnx,ppocrv5_latin_rec.onnx,onnxruntime" {
		t.Fatalf("fallback = %+v", f)
	}
	// The environment decides over the file, like the other infer settings.
	t.Setenv(docparser.InferFallbackEnv, "error")
	if got := remote.LocalFallback(); got != nil {
		t.Errorf("env error: %+v", got)
	}
	os.Unsetenv(docparser.InferFallbackEnv)

	// Catalog: the fallback files are a set of their own, offered for an explicit download; ONNX Runtime is listed as
	// used only for the fallback.
	if err := Save(&Config{Completed: true, InferURL: "https://a.example", InferStages: "layout,det,rec"}); err != nil {
		t.Fatal(err)
	}
	byID := map[string]settingsModel{}
	for _, m := range Catalog().List() {
		byID[m.ID] = settingsModel{m.Installed, m.Note}
	}
	if fb, ok := byID["fallback-ppocr"]; !ok || fb.installed {
		t.Errorf("fallback set: %+v (%v)", fb, ok)
	}
	if ort := byID["onnxruntime"]; ort.installed || !strings.Contains(ort.note, "local fallback") {
		t.Errorf("onnxruntime: %+v", ort)
	}
	// Error mode: no fallback set, and the runtime is not needed.
	if err := Save(&Config{Completed: true, InferURL: "https://a.example", InferStages: "layout,det,rec", InferFallback: "error"}); err != nil {
		t.Fatal(err)
	}
	byID = map[string]settingsModel{}
	for _, m := range Catalog().List() {
		byID[m.ID] = settingsModel{m.Installed, m.Note}
	}
	if _, ok := byID["fallback-ppocr"]; ok || !byID["onnxruntime"].installed {
		t.Errorf("error mode catalog: %+v", byID)
	}

	// The Indra engine: the det and rec files; the order model belongs to the Indra set already.
	if err := Save(&Config{Completed: true, Engine: EngineIndra, InferURL: "https://a.example", InferStages: "indra_det,indra_rec,indra_order"}); err != nil {
		t.Fatal(err)
	}
	fi := Load().LocalFallback()
	if fi == nil || !fi.Indra || len(fi.Specs) != 3 {
		t.Fatalf("indra fallback = %+v", fi)
	}
	var ids []string
	for _, m := range Catalog().List() {
		ids = append(ids, m.ID)
	}
	if !slices.Contains(ids, "fallback-indra") {
		t.Errorf("catalog = %v", ids)
	}
	for _, s := range modelSets() {
		if s.id == "fallback-indra" && len(s.specs) != 2 {
			t.Errorf("indra fallback set = %v", s.specs)
		}
	}
}

type settingsModel struct {
	installed bool
	note      string
}

func TestFallbackIdleSetting(t *testing.T) {
	t.Setenv(ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	r := Settings()
	c := &Config{}
	for _, tc := range []struct{ in, stored string }{{"30s", "30s"}, {"0", "0"}, {"10m0s", ""}, {"", ""}} {
		if _, errs := r.Update(c, map[string]any{"infer_fallback_idle": tc.in}); len(errs) > 0 || c.InferFallbackIdle != tc.stored {
			t.Errorf("%q: stored %q, %v", tc.in, c.InferFallbackIdle, errs)
		}
	}
	for _, bad := range []string{"soon", "-5m", "99999h"} {
		if _, errs := r.Update(&Config{}, map[string]any{"infer_fallback_idle": bad}); len(errs) == 0 {
			t.Errorf("%q was accepted", bad)
		}
		if err := (&Config{InferFallbackIdle: bad}).Validate(); err == nil || !strings.Contains(err.Error(), "infer_fallback_idle") {
			t.Errorf("%q in the file: %v", bad, err)
		}
	}
	if got := (&Config{Completed: true, InferURL: "https://h", InferFallbackIdle: "45s"}).Env()[docparser.InferFallbackIdleEnv]; got != "45s" {
		t.Errorf("env = %q", got)
	}
	if _, set := (&Config{Completed: true, InferURL: "https://h"}).Env()[docparser.InferFallbackIdleEnv]; set {
		t.Error("the default is exported")
	}
}
