package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

func TestStopGraceAndDrainTimeout(t *testing.T) {
	cases := []struct {
		env       string
		grace     time.Duration
		wantDrain time.Duration
	}{
		{"", 10 * time.Second, 9 * time.Second},
		{"30s", 30 * time.Second, 29 * time.Second},
		{"1s", time.Second, 500 * time.Millisecond},
		{"bogus", 10 * time.Second, 9 * time.Second},
		{"-5s", 10 * time.Second, 9 * time.Second},
	}
	for _, c := range cases {
		g := stopGrace(c.env)
		if g != c.grace {
			t.Errorf("stopGrace(%q) = %v, want %v", c.env, g, c.grace)
		}
		if d := drainTimeout(g); d != c.wantDrain {
			t.Errorf("drainTimeout(%v) = %v, want %v", g, d, c.wantDrain)
		}
		if drainTimeout(g) >= g {
			t.Errorf("drain %v must stay under the grace %v", drainTimeout(g), g)
		}
	}
}

// capture runs f with standard output and error redirected and returns what it printed.
func capture(t *testing.T, f func() int) (string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	code := f()
	os.Stdout, os.Stderr = oldOut, oldErr
	w.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(r)
	return b.String(), code
}

func TestConfigCommandNeverPrintsTheKey(t *testing.T) {
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	const key = "cli-key-0123456789"
	if out, code := capture(t, func() int { return runConfig([]string{"set", "infer_url", "https://a.example"}) }); code != 0 {
		t.Fatalf("set url: %d %s", code, out)
	}
	out, code := capture(t, func() int { return runConfig([]string{"set", "infer_token", key}) })
	if code != 0 || strings.Contains(out, key) || !strings.Contains(out, "(set)") {
		t.Fatalf("set token: %d %q", code, out)
	}
	out, _ = capture(t, func() int { return runConfig([]string{"show"}) })
	if strings.Contains(out, key) || !strings.Contains(out, config.Redacted) {
		t.Errorf("config show = %s", out)
	}
	if got := config.Load().InferToken; got != key {
		t.Errorf("saved key = %q", got)
	}
	// A rejected key is not echoed either.
	out, code = capture(t, func() int { return runConfig([]string{"set", "infer_token", "a\nb" + key}) })
	if code == 0 || strings.Contains(out, key) {
		t.Errorf("bad key: %d %q", code, out)
	}
	// Moving the address removes the key and says so.
	out, code = capture(t, func() int { return runConfig([]string{"set", "infer_url", "https://other.example"}) })
	if code != 0 || !strings.Contains(out, "key was removed") || config.Load().InferToken != "" {
		t.Errorf("move: %d %q", code, out)
	}
}

// `models list` says whether an outage of the inference server has local models to run on, and `models download`
// is where they are fetched (explicitly).
func TestModelsListReportsTheLocalFallback(t *testing.T) {
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	models := t.TempDir()
	t.Setenv("GLEANN_DOCPARSER_MODELS", models)
	t.Setenv("GLEANN_ORT_LIB", filepath.Join(t.TempDir(), "libonnxruntime.so"))
	for _, k := range []string{docparser.InferURLEnv, docparser.InferStagesEnv, docparser.InferFallbackEnv} {
		t.Setenv(k, "")
		os.Unsetenv(k) // an empty variable would win over the config file
	}
	list := func() string {
		out, code := capture(t, func() int { return runModels([]string{"list"}) })
		if code != 0 {
			t.Fatalf("models list: %d %s", code, out)
		}
		return out
	}
	if out := list(); strings.Contains(out, "fallback:") {
		t.Errorf("a fallback line without a server:\n%s", out)
	}
	if err := config.Save(&config.Config{Completed: true, InferURL: "https://a.example", InferStages: "det,rec"}); err != nil {
		t.Fatal(err)
	}
	out := list()
	for _, want := range []string{"fallback: missing", "ppocrv5_mobile_det.onnx", "onnxruntime", "models download"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	// Install the two files of the stages that run on the server (sizes only: listing does not hash) and the library.
	p, _ := docparser.ProfileByName("latin")
	for _, m := range docparser.FallbackSpecs(p, []string{docparser.StageDet, docparser.StageRec}) {
		if err := os.WriteFile(filepath.Join(models, m.File), make([]byte, m.Size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(os.Getenv("GLEANN_ORT_LIB"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := list(); !strings.Contains(out, "fallback: ready") {
		t.Errorf("list does not say the fallback is ready:\n%s", out)
	}
	// In error mode there is no fallback to report.
	if err := config.Save(&config.Config{Completed: true, InferURL: "https://a.example", InferStages: "det,rec", InferFallback: "error"}); err != nil {
		t.Fatal(err)
	}
	if out := list(); strings.Contains(out, "fallback:") {
		t.Errorf("a fallback line in error mode:\n%s", out)
	}
}

func TestDownloadAddsTheFallbackFilesOfRemoteStages(t *testing.T) {
	p, _ := docparser.ProfileByName("latin")
	remote := []string{docparser.StageDet, docparser.StageRec}
	have := docparser.StageModelsFor(p, remote) // layout + the character list
	f := &config.LocalFallback{Specs: docparser.FallbackSpecs(p, remote)}
	got := withFallbackSpecs(have, f)
	files := map[string]bool{}
	for _, m := range got {
		files[m.File] = true
	}
	if len(got) != len(have)+2 || !files[p.Det.File] || !files[p.Rec.File] || !files[docparser.LayoutModel.File] {
		t.Errorf("files = %v", files)
	}
	if again := withFallbackSpecs(got, f); len(again) != len(got) {
		t.Errorf("a file was added twice: %d -> %d", len(got), len(again))
	}
}
