package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
)

func key(s string) tea.KeyMsg {
	switch s {
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

type harness struct {
	m           Model
	downloads   [][]string // dir, file names per call
	saved       *config.Config
	installed   int
	ortInstalls int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	t.Setenv("GLEANN_INDRA_MODELS", t.TempDir())
	t.Setenv("GLEANN_DOCPARSER_MODELS", t.TempDir())
	t.Setenv("GLEANN_DOCLING_MODELS", t.TempDir())
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	h := &harness{}
	h.m = New(&config.Config{}, Hooks{
		Install: func() error { h.installed++; return nil },
		Download: func(_ context.Context, dir string, specs []docparser.ModelSpec) error {
			row := []string{dir}
			for _, s := range specs {
				row = append(row, s.File)
			}
			h.downloads = append(h.downloads, row)
			return nil
		},
		InstallORT: func(context.Context) error { h.ortInstalls++; return nil },
		Save:       func(c *config.Config) error { cp := *c; h.saved = &cp; return nil },
	})
	return h
}

func (h *harness) press(keys ...string) tea.Cmd {
	var cmd tea.Cmd
	for _, k := range keys {
		var next tea.Model
		next, cmd = h.m.Update(key(k))
		h.m = next.(Model)
	}
	return cmd
}

// run executes a command returned by Update and feeds its message back.
func (h *harness) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	next, _ := h.m.Update(cmd())
	h.m = next.(Model)
}

func TestEngineCyclesAndSaves(t *testing.T) {
	h := newHarness(t)
	h.press("right", "right") // auto -> paddle -> indra
	if h.m.cfg.Engine != config.EngineIndra {
		t.Fatalf("engine = %q", h.m.cfg.Engine)
	}
	h.press("left", "left", "left") // indra -> paddle -> auto -> off
	if h.m.cfg.Engine != config.EngineOff {
		t.Fatalf("engine = %q after wrap-around", h.m.cfg.Engine)
	}
	h.press("s")
	if h.saved == nil || !h.saved.Completed || h.saved.Engine != config.EngineOff {
		t.Fatalf("saved = %+v", h.saved)
	}
}

func TestQuitDoesNotSave(t *testing.T) {
	h := newHarness(t)
	h.press("right", "q")
	if h.saved != nil || h.m.Saved() {
		t.Fatal("q must discard the changes")
	}
}

func TestDeepNeedsVLM(t *testing.T) {
	h := newHarness(t)
	h.press("down", "down", "down", "right") // cursor on Deep tables, VLM off
	if h.m.cfg.Deep {
		t.Fatal("deep tables enabled without the VLM")
	}
	h.press("up", "right", "down", "right") // VLM on, then Deep on
	if !h.m.cfg.VLM || !h.m.cfg.Deep {
		t.Fatalf("vlm=%v deep=%v", h.m.cfg.VLM, h.m.cfg.Deep)
	}
	h.press("up", "right") // VLM off again clears deep
	if h.m.cfg.VLM || h.m.cfg.Deep {
		t.Fatalf("turning the VLM off kept deep=%v", h.m.cfg.Deep)
	}
}

func TestIndraDownloadAsksForLicense(t *testing.T) {
	h := newHarness(t)
	h.press("right", "right")                       // indra
	h.press("down", "down", "down", "down", "down") // Download models row
	cmd := h.press("enter")
	if h.m.mode != modeLicense || cmd != nil || len(h.downloads) != 0 {
		t.Fatalf("mode=%v downloads=%v: the license prompt must come first", h.m.mode, h.downloads)
	}
	if !strings.Contains(h.m.View(), "OpenRAIL") {
		t.Error("license text not shown")
	}

	h.press("n") // decline
	if h.m.cfg.IndraLicenseAccepted || len(h.downloads) != 0 {
		t.Fatal("declining must not download or record acceptance")
	}

	h.press("enter") // ask again
	cmd = h.press("y")
	if !h.m.cfg.IndraLicenseAccepted {
		t.Fatal("acceptance not recorded")
	}
	h.run(cmd) // the download starts only now
	if len(h.downloads) != 1 {
		t.Fatalf("downloads = %v", h.downloads)
	}
	got := strings.Join(h.downloads[len(h.downloads)-1], " ")
	for _, f := range []string{"det.onnx", "rec.onnx", "order.onnx", "meta.json"} {
		if !strings.Contains(got, f) {
			t.Errorf("download misses %s: %s", f, got)
		}
	}
}

func TestAcceptedLicenseSkipsPrompt(t *testing.T) {
	h := newHarness(t)
	h.m.cfg.IndraLicenseAccepted = true
	h.press("right", "right", "down", "down", "down", "down", "down")
	cmd := h.press("enter")
	if h.m.mode != modeMenu || cmd == nil {
		t.Fatalf("mode=%v cmd=%v", h.m.mode, cmd)
	}
	h.run(cmd)
	if len(h.downloads) != 1 {
		t.Fatalf("downloads = %v", h.downloads)
	}
}

func TestDownloadErrorIsShown(t *testing.T) {
	h := newHarness(t)
	h.m.hooks.Download = func(context.Context, string, []docparser.ModelSpec) error { return errors.New("offline") }
	h.press("down", "down", "down", "down", "down") // Download models, engine auto -> PP-OCR set
	h.run(h.press("enter"))
	if !strings.Contains(h.m.status, "offline") || h.m.busy {
		t.Fatalf("status = %q busy=%v", h.m.status, h.m.busy)
	}
}

func TestInstallHook(t *testing.T) {
	h := newHarness(t)
	h.press("down", "down", "down", "down", "down", "down", "enter")
	if h.installed != 1 {
		t.Fatalf("install calls = %d", h.installed)
	}
}

// A missing libonnxruntime is installed by the same "Download models" step.
func TestDownloadInstallsMissingRuntime(t *testing.T) {
	if !docparser.ORTDownloadSupported() {
		t.Skip("no pinned runtime for this platform")
	}
	t.Setenv("GLEANN_ORT_LIB", filepath.Join(t.TempDir(), "absent.so"))
	h := newHarness(t)
	h.press("down", "down", "down", "down", "down") // Download models row
	h.run(h.press("enter"))
	if h.ortInstalls != 1 {
		t.Fatalf("runtime installs = %d, want 1", h.ortInstalls)
	}
}

func TestViewBrandingAndAppearance(t *testing.T) {
	h := newHarness(t)
	v := h.m.View()
	// Should show Logo/Banner characters
	if !strings.Contains(v, "╔═╗") {
		t.Error("View does not contain Gleann ASCII logo")
	}
	// Should show subtitle
	if !strings.Contains(v, "Local document extraction & OCR companion for gleann") {
		t.Error("View does not contain companion subtitle")
	}
	// Should show active arrow indicator
	if !strings.Contains(v, "▸") {
		t.Error("View does not contain active arrow indicator ▸")
	}
	// Should show icons
	if !strings.Contains(v, "Page parser") || !strings.Contains(v, "Granite VLM") {
		t.Error("View does not contain expected menu item titles")
	}
}

// With every stage on the inference server the setup screen neither asks for
// ONNX Runtime nor lists the layout and PP-OCR .onnx files.
func TestSetupNeedsNoONNXRuntimeWhenEveryStageIsRemote(t *testing.T) {
	for _, name := range []string{docparser.InferURLEnv, docparser.InferStagesEnv} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	local := New(&config.Config{}, Hooks{})
	if !local.needsORT() {
		t.Fatal("a local setup needs ONNX Runtime")
	}
	remote := New(&config.Config{InferURL: "https://a.example"}, Hooks{})
	if remote.needsORT() {
		t.Fatal("an all-remote setup does not need ONNX Runtime")
	}
	for _, s := range remote.sets() {
		for _, sp := range s.specs {
			if strings.HasSuffix(sp.File, ".onnx") {
				t.Errorf("%s lists %s", s.name, sp.File)
			}
		}
	}
	if !New(&config.Config{InferURL: "https://a.example", InferStages: "det"}, Hooks{}).needsORT() {
		t.Error("a stage left local needs ONNX Runtime")
	}
}

// A setup with a stage on the inference server shows whether an outage has local models to run on, and offers no
// automatic download of them.
func TestSetupShowsTheLocalFallback(t *testing.T) {
	models := t.TempDir()
	t.Setenv("GLEANN_DOCPARSER_MODELS", models)
	t.Setenv("GLEANN_ORT_LIB", filepath.Join(t.TempDir(), "libonnxruntime.so"))
	for _, name := range []string{docparser.InferURLEnv, docparser.InferStagesEnv, docparser.InferFallbackEnv} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := &config.Config{InferURL: "https://a.example", InferStages: "det,rec"}
	m := New(cfg, Hooks{})
	if v := New(&config.Config{InferURL: "https://a.example"}, Hooks{}).View(); strings.Contains(v, "libonnxruntime not needed") ||
		!strings.Contains(v, "needed only for the local fallback") {
		t.Errorf("every stage is remote: the screen contradicts the fallback line:\n%s", v)
	}
	if v := m.View(); !strings.Contains(v, "local fallback") || !strings.Contains(v, "fallback: missing") || !strings.Contains(v, "ppocrv5_mobile_det.onnx") {
		t.Errorf("view does not report the missing fallback:\n%s", v)
	}
	for _, s := range m.sets() {
		for _, sp := range s.specs {
			if sp.File == "ppocrv5_mobile_det.onnx" || sp.File == "ppocrv5_latin_rec.onnx" {
				t.Errorf("setup would download the fallback file %s by itself", sp.File)
			}
		}
	}
	p, _ := docparser.ProfileByName("latin")
	for _, sp := range docparser.FallbackSpecs(p, []string{docparser.StageDet, docparser.StageRec}) {
		if err := os.WriteFile(filepath.Join(models, sp.File), make([]byte, sp.Size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(os.Getenv("GLEANN_ORT_LIB"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v := m.View(); !strings.Contains(v, "fallback: ready") {
		t.Errorf("view does not report the ready fallback:\n%s", v)
	}
	cfg.InferFallback = "error"
	if v := New(cfg, Hooks{}).View(); strings.Contains(v, "local fallback") {
		t.Errorf("a fallback line in error mode:\n%s", v)
	}
}

// Setup writes what was changed on it, not the whole file it opened: a value
// changed meanwhile in the web form or with `config set` stays.
func TestSetupKeepsSettingsChangedMeanwhile(t *testing.T) {
	h := newHarness(t)
	opened := &config.Config{Completed: true, VLM: true, Deep: true, DPI: 150}
	if err := config.Save(opened); err != nil {
		t.Fatal(err)
	}
	m := New(config.Load(), Hooks{})
	if err := config.Save(&config.Config{Completed: true, VLM: true, Deep: true, DPI: 300, Offline: true, Threads: 6}); err != nil {
		t.Fatal(err)
	}
	h.m = m
	h.press("right", "s") // engine auto -> paddle, save
	c := config.Load()
	if c.Engine != config.EnginePaddle || c.DPI != 300 || !c.Offline || c.Threads != 6 || !c.Deep {
		t.Errorf("saved %+v", c)
	}

	// The VLM went off meanwhile: deep tables cannot stay on without it.
	if err := config.Save(&config.Config{Completed: true}); err != nil {
		t.Fatal(err)
	}
	h.m = New(&config.Config{Completed: true, VLM: true}, Hooks{})
	h.press("down", "down", "down", "right", "s") // deep tables on
	if c := config.Load(); c.Deep || c.VLM {
		t.Errorf("saved %+v", c)
	}
}

// The model directories of the settings file count, not only the variables.
func TestSetupUsesTheModelDirectoriesOfTheSettings(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{docparser.ModelDirEnv, docparser.VLMModelDirEnv, indra.ModelDirEnv, docparser.LibEnv} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	lib := filepath.Join(t.TempDir(), "libonnxruntime.so")
	if err := os.WriteFile(lib, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.m.cfg.VLM, h.m.cfg.IndraLicenseAccepted = true, true
	h.m.cfg.ParserModels, h.m.cfg.VLMModels, h.m.cfg.IndraModels, h.m.cfg.ORTLib = "/data/ppocr", "/data/vlm", "/data/indra", lib
	h.run(h.press("down", "down", "down", "down", "down", "enter"))
	h.m.cfg.Engine = config.EngineIndra
	h.run(h.press("enter"))
	dirs := ""
	for _, d := range h.downloads {
		dirs += d[0] + " "
	}
	if dirs != "/data/ppocr /data/vlm /data/indra /data/vlm " || h.ortInstalls != 0 {
		t.Errorf("downloads into %q, %d runtime installs", dirs, h.ortInstalls)
	}

	t.Setenv(docparser.ModelDirEnv, "/env/ppocr") // a variable wins, as in the engine
	if d := h.m.cfg.ParserModelDir(); d != "/env/ppocr" {
		t.Errorf("directory %q", d)
	}
}

func TestLicenseAcceptanceStaysWithoutSave(t *testing.T) {
	h := newHarness(t)
	h.m.hooks.Save = config.Save
	h.press("right", "right", "down", "down", "down", "down", "down", "enter")
	h.run(h.press("Y")) // a capital letter counts too
	if len(h.downloads) != 1 {
		t.Fatalf("downloads = %v", h.downloads)
	}
	h.press("q")
	c := config.Load()
	if !c.IndraLicenseAccepted || c.Engine != "" || c.Completed {
		t.Errorf("saved %+v, want the acceptance only", c)
	}
	if err := config.Check(); err != nil {
		t.Errorf("an accepted license alone is reported: %v", err)
	}
}

func TestSetupSaysWhenTheVLMReadsNothing(t *testing.T) {
	h := newHarness(t)
	h.m.cfg.VLM = true
	if v := h.m.View(); !strings.Contains(v, "VLM page budget") {
		t.Errorf("no hint about the page budget:\n%s", v)
	}
	h.m.cfg.VLMMaxPages = 5
	if v := h.m.View(); strings.Contains(v, "VLM page budget") {
		t.Errorf("hint with a budget:\n%s", v)
	}
}

func TestModelChecksFollowTheSettings(t *testing.T) {
	for want, c := range map[string]config.Config{
		"--profile latin":         {},
		"--profile chinese --vlm": {Engine: config.EnginePaddle, Profile: "chinese", VLM: true},
		"--indra":                 {Engine: config.EngineIndra},
		"--profile latin --indra": {PreferIndra: true, IndraLicenseAccepted: true},
		"--vlm":                   {Engine: config.EngineOff, VLM: true},
		"":                        {Engine: config.EngineTesseract},
	} {
		var got []string
		for _, args := range modelChecks(&c) {
			got = append(got, args[2:]...)
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("%+v: %q, want %q", c, g, want)
		}
	}
}

func TestTypedPathAndConfirm(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for in, want := range map[string]string{
		"": "", "/a/my file.pdf": "/a/my file.pdf", "'/a/my file.pdf'": "/a/my file.pdf", "~/b c.pdf": filepath.Join(home, "b c.pdf"),
	} {
		if got := typedPath(readLine(strings.NewReader(in + "\n"))); got != filepath.FromSlash(want) {
			t.Errorf("typedPath(%q) = %q, want %q", in, got, want)
		}
	}
	if got := typedPath("-x.pdf"); !filepath.IsAbs(got) {
		t.Errorf("a name like a flag stays %q", got)
	}
	for in, want := range map[string]bool{"": false, "\n": false, "n\n": false, "remove\n": false, "y\n": true, "YES\n": true} {
		if confirm(strings.NewReader(in), "?") != want {
			t.Errorf("confirm(%q) = %v", in, !want)
		}
	}
}
