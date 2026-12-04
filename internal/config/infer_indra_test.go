package config

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
)

var indraKeys = []string{"infer_model_indra_det", "infer_model_indra_rec", "infer_model_indra_order", "infer_indra_classes", "infer_indra_order_lines"}

// The Indra keys are listed, validated, saved, exported and editable over HTTP like the other model names.
func TestIndraInferSettings(t *testing.T) {
	useTemp(t)
	r := Settings()
	have := map[string]bool{}
	for _, f := range r.Fields {
		have[f.Key] = true
	}
	for _, k := range indraKeys {
		if !have[k] {
			t.Errorf("setting %s is not offered", k)
		}
		if _, ok := NeedsToken[k]; ok {
			t.Errorf("%s needs the access token: only the address, key and stage list do", k)
		}
	}
	bad := map[string]any{"infer_indra_classes": "klingon", "infer_indra_order_lines": 1.0, "infer_model_indra_rec": "a b", "infer_stages": "det,indra_x"}
	for key, v := range bad {
		if err := r.Set(&Config{}, key, v); err == nil {
			t.Errorf("%s=%v accepted", key, v)
		}
	}
	c := &Config{}
	_, errs := r.Update(c, map[string]any{"infer_url": "https://h", "infer_stages": "indra_order,indra_det,indra_rec", "infer_indra_classes": "tr-en",
		"infer_indra_order_lines": 128.0, "infer_model_indra_rec": "rec_tr@2", "infer_model_indra_det": "indra_det"})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if c.InferStages != "indra_det,indra_rec,indra_order" || c.InferIndraClasses != "tr-en" || c.InferModelIndraDet != "" {
		t.Errorf("stored: %+v", c)
	}
	// Auto and the default order limit are stored as empty.
	c = &Config{}
	if _, errs := r.Update(c, map[string]any{"infer_url": "https://h", "infer_indra_classes": "auto"}); len(errs) > 0 || c.InferIndraClasses != "" {
		t.Errorf("auto stored as %q (%v)", c.InferIndraClasses, errs)
	}
	c = &Config{Completed: true, InferURL: "https://h", InferStages: "indra_det,indra_rec,indra_order", InferModelIndraRec: "rec_tr@2", InferIndraClasses: "tr-en", InferIndraOrderLines: 128}
	env := c.Env()
	if env[docparser.InferModelIndraRecEnv] != "rec_tr@2" || env[docparser.InferIndraClassesEnv] != "tr-en" || env[docparser.InferIndraOrderLinesEnv] != "128" ||
		env[docparser.InferStagesEnv] != "indra_det,indra_rec,indra_order" {
		t.Errorf("env = %v", env)
	}
	// Over HTTP without the token: the model names and limits change, the stage list does not.
	if err := Save(&Config{Completed: true, InferURL: "https://h"}); err != nil {
		t.Fatal(err)
	}
	noToken := SettingsHandler(nil, nil)
	if w := putJSON(noToken, `{"values":{"infer_indra_order_lines":64,"infer_indra_classes":"full","infer_model_indra_order":"o@3"}}`); w.Code != http.StatusOK {
		t.Errorf("model settings over HTTP: %d %s", w.Code, w.Body)
	}
	if got := Load(); got.InferIndraOrderLines != 64 || got.InferIndraClasses != "full" || got.InferModelIndraOrder != "o@3" {
		t.Errorf("saved %+v", got)
	}
	if w := putJSON(noToken, `{"values":{"infer_stages":"indra_det"}}`); w.Code != http.StatusForbidden {
		t.Errorf("stages over HTTP without the token: %d", w.Code)
	}
}

// Indra stages are not PP-OCR stages: they do not make the PP-OCR parser remote, and they decide the Indra files.
func TestIndraStagesFollowTheSettings(t *testing.T) {
	useTemp(t)
	for _, name := range []string{docparser.InferURLEnv, docparser.InferStagesEnv} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	c := &Config{InferURL: "https://a.example", InferStages: "indra_det,indra_rec"}
	if got := c.RemoteStages(); got != nil {
		t.Errorf("PP-OCR stages = %v", got)
	}
	got := c.RemoteIndraStages()
	if len(got) != 2 || !indra.NeedsONNXRuntimeFor(got) {
		t.Fatalf("Indra stages = %v", got)
	}
	var files []string
	for _, m := range indra.ModelsFor(got) {
		files = append(files, m.File)
	}
	if strings.Join(files, " ") != "order.onnx meta.json" {
		t.Errorf("files = %v: want the order model and the vocabulary", files)
	}
	if all := (&Config{InferURL: "https://a.example", InferStages: "indra_det,indra_rec,indra_order"}); indra.NeedsONNXRuntimeFor(all.RemoteIndraStages()) {
		t.Error("all three Indra stages remote still wants ONNX Runtime")
	}
	if got := (&Config{InferURL: "https://a.example"}).RemoteIndraStages(); got != nil {
		t.Errorf("the default stages include Indra: %v", got)
	}
}
