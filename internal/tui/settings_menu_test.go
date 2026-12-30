package tui

import (
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/tevfik/gleann-plugin-docs/internal/config"
)

func settingsKeys(m tea.Model, keys ...tea.KeyMsg) SettingsModel {
	for _, k := range keys {
		m, _ = m.Update(k)
	}
	return m.(SettingsModel)
}

func settingsOn(t *testing.T, c *config.Config, key string) SettingsModel {
	t.Helper()
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	if err := config.Save(c); err != nil {
		t.Fatal(err)
	}
	m := NewSettingsModel()
	for i, k := range m.rows() {
		if k == key {
			m.cursor = i
			return m
		}
	}
	t.Fatalf("no row %q in %v", key, m.rows())
	return m
}

func TestSettingsMenuShowsTheSettingsSetupLacks(t *testing.T) {
	m := settingsOn(t, &config.Config{Completed: true}, "threads")
	v := m.View()
	for _, want := range []string{"CPU threads", "Offline", "ONNX Runtime library", "PATHS"} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q", want)
		}
	}
	if strings.Contains(v, "VLM page budget") {
		t.Error("VLM tuning shown while the VLM is off")
	}
}

func TestSettingsMenuEditsAndValidates(t *testing.T) {
	right, enter := tea.KeyMsg{Type: tea.KeyRight}, tea.KeyMsg{Type: tea.KeyEnter}
	m := settingsOn(t, &config.Config{Completed: true}, "threads")
	m = settingsKeys(m, right, right)
	if c := config.Load(); c.Threads != 5 { // 0 (auto) -> 4, the minimum -> 5
		t.Errorf("threads after → →: %d", c.Threads)
	}
	m = settingsKeys(m, enter, tea.KeyMsg{Type: tea.KeyCtrlU}, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("12")}, enter)
	if c := config.Load(); c.Threads != 12 || m.editing {
		t.Errorf("typed threads: %d (editing %v)", c.Threads, m.editing)
	}

	m = settingsOn(t, &config.Config{Completed: true}, "soffice")
	m = settingsKeys(m, enter, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/no/such/soffice")}, enter)
	if m.err == nil || !m.editing || config.Load().SOffice != "" {
		t.Errorf("a missing path was accepted: %v", m.err)
	}
}

func TestSettingsMenuNeverEchoesTheKeyAndSaysWhenItIsDropped(t *testing.T) {
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	typed := func(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }
	const key = "tui-key-0123456789"
	m := settingsOn(t, &config.Config{Completed: true, InferURL: "https://a.example"}, "infer_token")
	m = settingsKeys(m, enter, typed(key))
	if v := m.View(); strings.Contains(v, key) || !strings.Contains(v, strings.Repeat("•", len(key))) {
		t.Errorf("the edit line shows the key:\n%s", v)
	}
	m = settingsKeys(m, enter)
	if c := config.Load(); c.InferToken != key || m.editing {
		t.Fatalf("key not saved: %v (editing %v)", m.err, m.editing)
	}
	if v := m.View(); strings.Contains(v, key) {
		t.Errorf("the saved key is shown:\n%s", v)
	}

	// Enter on the empty box keeps the key; del on the row removes it.
	if m = settingsKeys(m, enter, enter); config.Load().InferToken != key || m.editing || !strings.Contains(m.notice, "Kept") {
		t.Errorf("enter, enter: key %q, notice %q", config.Load().InferToken, m.notice)
	}

	// Moving the address through the TUI removes the key and says so.
	for i, k := range m.rows() {
		if k == "infer_url" {
			m.cursor = i
		}
	}
	m = settingsKeys(m, enter, tea.KeyMsg{Type: tea.KeyCtrlU}, typed("https://b.example"), enter)
	if c := config.Load(); c.InferURL != "https://b.example" || c.InferToken != "" {
		t.Errorf("config = %+v (%v)", c, m.err)
	}
	if !strings.Contains(m.notice, "key was removed") {
		t.Errorf("notice = %q", m.notice)
	}
}

func TestSettingsMenuShowsTheIndraInferenceKeys(t *testing.T) {
	m := settingsOn(t, &config.Config{Completed: true, InferURL: "https://a.example"}, "infer_url")
	rows := map[string]bool{}
	for _, k := range m.rows() {
		rows[k] = true
	}
	for _, k := range []string{"infer_model_indra_det", "infer_model_indra_rec", "infer_model_indra_order", "infer_indra_classes", "infer_indra_order_lines"} {
		if !rows[k] {
			t.Errorf("the settings menu has no row for %s", k)
		}
	}
	if v := m.View(); !strings.Contains(v, "Indra character set") || !strings.Contains(v, "Indra reading-order model name") {
		t.Error("view lacks the Indra inference settings")
	}
}

func TestSettingsMenuShowsAndEditsTheFallback(t *testing.T) {
	right := tea.KeyMsg{Type: tea.KeyRight}
	m := settingsOn(t, &config.Config{Completed: true, InferURL: "https://a.example"}, "infer_fallback")
	if v := m.View(); !strings.Contains(v, "When the server is unavailable") || !strings.Contains(v, "local") {
		t.Errorf("the view does not show the fallback setting:\n%s", v)
	}
	m = settingsKeys(m, right)
	if c := config.Load(); c.InferFallback != "error" {
		t.Errorf("after →: %q (%v)", c.InferFallback, m.err)
	}
	if v := m.View(); !strings.Contains(v, "error") {
		t.Errorf("the view still shows local:\n%s", v)
	}
	m = settingsKeys(m, right)
	if c := config.Load(); c.InferFallback != "" {
		t.Errorf("after → →: %q, want the default (stored as empty)", c.InferFallback)
	}
}

func TestIndraLicenseIsOfferedInAutoMode(t *testing.T) {
	m := settingsOn(t, &config.Config{Completed: true, PreferIndra: true}, "indra_license_accepted")
	if v := m.View(); !strings.Contains(v, "USD 5M") {
		t.Errorf("the help does not give the limit of the license:\n%s", v)
	}
}
