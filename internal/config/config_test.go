package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

func useTemp(t *testing.T) {
	t.Helper()
	t.Setenv(ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
}

func TestSaveLoadRoundTrip(t *testing.T) {
	useTemp(t)
	want := &Config{Engine: EngineIndra, Profile: "chinese", DPI: 200, VLM: true, Deep: true, IndraLicenseAccepted: true, Completed: true}
	if err := Save(want); err != nil {
		t.Fatal(err)
	}
	if got := *Load(); got != *want {
		t.Fatalf("got %+v, want %+v", got, *want)
	}
}

func TestValidateRejects(t *testing.T) {
	useTemp(t)
	for _, c := range []Config{{Engine: "klingon"}, {TesseractLangs: "tur eng"}, {TesseractLangs: "-c x"}, {Profile: "klingon"}, {DPI: 10}, {DPI: 9000}} {
		if err := Save(&c); err == nil {
			t.Errorf("%+v was accepted", c)
		}
	}
	if _, err := os.Stat(Path()); err == nil {
		t.Error("an invalid config was written")
	}
}

func TestApplyNeverOverridesEnvironment(t *testing.T) {
	useTemp(t)
	for _, k := range []string{"GLEANN_DOCLING_ONNX_ENGINE", "GLEANN_DOCLING_DPI", "GLEANN_DOCLING_VLM", "GLEANN_DOCLING_ONNX_DEEP", "GLEANN_DOCLING_OCR_PROFILE", "GLEANN_DOCLING_ONNX"} {
		t.Setenv(k, "") // register for restore
		os.Unsetenv(k)
	}
	if err := Save(&Config{Engine: EngineIndra, DPI: 200, VLM: true, Completed: true}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GLEANN_DOCLING_DPI", "300") // explicit variable wins
	Apply()
	if got := os.Getenv("GLEANN_DOCLING_DPI"); got != "300" {
		t.Errorf("DPI = %q, the variable was overridden", got)
	}
	if got := os.Getenv("GLEANN_DOCLING_ONNX_ENGINE"); got != "indra" {
		t.Errorf("engine = %q", got)
	}
	if got := os.Getenv("GLEANN_DOCLING_VLM"); got != "1" {
		t.Errorf("vlm = %q", got)
	}
	if got := os.Getenv("GLEANN_DOCLING_ONNX_DEEP"); got != "0" {
		t.Errorf("deep without its flag = %q", got)
	}
}

func TestApplyIgnoresIncompleteConfig(t *testing.T) {
	useTemp(t)
	os.Unsetenv("GLEANN_DOCLING_ONNX_ENGINE")
	t.Setenv("GLEANN_DOCLING_ONNX_ENGINE", "")
	os.Unsetenv("GLEANN_DOCLING_ONNX_ENGINE")
	_ = Save(&Config{Engine: EngineIndra}) // Completed=false
	if set := Apply(); len(set) != 0 {
		t.Errorf("applied an unfinished config: %v", set)
	}
}

// scan_text_coverage is a number in (0,1), or 0 for the default; it reaches the engine as its variable.
func TestScanTextCoverageKey(t *testing.T) {
	useTemp(t)
	for _, v := range []float64{-0.1, 1, 2} {
		if err := Save(&Config{ScanTextCoverage: v}); err == nil {
			t.Errorf("scan_text_coverage %v was accepted", v)
		}
	}
	if err := Save(&Config{ScanTextCoverage: 0.2, Completed: true}); err != nil {
		t.Fatal(err)
	}
	if got := Load().Env()["GLEANN_DOCS_SCAN_TEXT_COVERAGE"]; got != "0.2" {
		t.Errorf("env = %q", got)
	}
	if _, has := (&Config{}).Env()["GLEANN_DOCS_SCAN_TEXT_COVERAGE"]; has {
		t.Error("the default is exported")
	}
}

func TestPreferIndraRequiresAcceptedLicenseAndAutoEngine(t *testing.T) {
	useTemp(t)
	// Without license acceptance, prefer_indra is NOT exported to the engine.
	c := &Config{PreferIndra: true, Completed: true}
	if _, has := c.Env()["GLEANN_DOCLING_PREFER_INDRA"]; has {
		t.Fatal("prefer_indra exported without indra_license_accepted")
	}
	// With license accepted and auto/default engine, it IS exported.
	c.IndraLicenseAccepted = true
	if got := c.Env()["GLEANN_DOCLING_PREFER_INDRA"]; got != "1" {
		t.Fatalf("GLEANN_DOCLING_PREFER_INDRA = %q, want 1", got)
	}
	// Explicit non-auto engine does not export auto preference.
	c.Engine = EnginePaddle
	if _, has := c.Env()["GLEANN_DOCLING_PREFER_INDRA"]; has {
		t.Fatal("prefer_indra exported when engine=paddle")
	}
	// Round-trip through Settings().Update.
	target := &Config{}
	if _, errs := Settings().Update(target, map[string]any{"prefer_indra": true}); len(errs) > 0 || !target.PreferIndra {
		t.Fatalf("Settings().Update prefer_indra: errs=%v val=%v", errs, target.PreferIndra)
	}
}

// A settings file that is not used, or not all of it, is reported.
func TestCheckReportsABadFile(t *testing.T) {
	useTemp(t)
	t.Setenv(docparser.InferURLEnv, "")
	for body, want := range map[string]string{
		`{"completed": true, "engine": "auto"}`:                                           "",
		`{"completed": true, "engine": "auto",}`:                                          "not valid JSON",
		`{"completed": true, "dpi": "high"}`:                                              "dpi",
		`{"completed": true, "engine": "klingon"}`:                                        "klingon",
		`{"engine": "off"}`:                                                               "completed",
		`{"completed": false}`:                                                            "",
		`{"completed": true, "infer_url": "http://u:p@127.0.0.9"}`:                        "infer_url",
		`{"completed": true, "infer_url": "ftp://127.0.0.9/x"}`:                           "infer_url",
		`{"completed": true, "infer_model_det": "a b", "infer_url": "https://127.0.0.9"}`: "infer_model_det",
	} {
		if err := os.WriteFile(Path(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		err := Check()
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q named", body, err, want)
		}
		if pub := PublicText(err); !strings.Contains(pub, want) || strings.Contains(pub, "127.0.0.9") || strings.Contains(pub, Path()) {
			t.Errorf("%s: for /health: %q", body, pub)
		}
	}
	_ = os.Remove(Path())
	if err := Check(); err != nil || PublicText(nil) != "" {
		t.Errorf("no file: %v", err)
	}
}
