package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/tevfik/gleann-plugin-docs/internal/config"
)

// fits checks that a view is complete in a terminal of 80x24: what does not
// fit is cut by the renderer, the top lines first.
func fits(t *testing.T, name, view string, want ...string) {
	t.Helper()
	l := strings.Split(view, "\n")
	if len(l) > 24 {
		t.Errorf("%s: %d lines", name, len(l))
	}
	for _, s := range l {
		if lipgloss.Width(s) > 80 {
			t.Errorf("%s: %d columns: %s", name, lipgloss.Width(s), s)
		}
	}
	for _, w := range want {
		if !strings.Contains(view, w) {
			t.Errorf("%s: %q is not shown:\n%s", name, w, view)
		}
	}
}

func TestScreensFitASmallTerminal(t *testing.T) {
	size := tea.WindowSizeMsg{Width: 80, Height: 24}
	down := tea.KeyMsg{Type: tea.KeyDown}

	cfg := &config.Config{Completed: true, VLM: true, InferURL: "https://a.example"}
	var m tea.Model = NewHomeModelWithConfig(cfg)
	m, _ = m.Update(size)
	for _, it := range m.(HomeModel).items {
		fits(t, "home", m.View(), "▸ "+it.icon+" "+it.title, "q quit", "companion for gleann")
		m, _ = m.Update(down)
	}

	m, _ = settingsOn(t, cfg, "engine").Update(size)
	for _, key := range m.(SettingsModel).rows() {
		want := "▸ ← Back"
		if key != "" {
			want = "▸ " + m.(SettingsModel).field(key).Label
		}
		fits(t, "settings", m.View(), want, "⚙  Settings", "esc back")
		m, _ = m.Update(down)
	}

	h := newHarness(t)
	h.m.cfg.VLM = true
	m, _ = h.m.Update(size)
	for _, it := range h.m.itemsMeta() {
		fits(t, "setup", m.View(), "▸ "+it.icon+" "+it.title, "Config:", "s save")
		m, _ = m.Update(down)
	}
	h.m.width, h.m.height, h.m.mode = 80, 24, modeLicense
	fits(t, "license", h.m.View(), "USD 5M", "[y/N]")
}

func TestLongInputShowsItsEnd(t *testing.T) {
	m := settingsOn(t, &config.Config{Completed: true}, "infer_url")
	m.width, m.height = 80, 24
	m = settingsKeys(m, tea.KeyMsg{Type: tea.KeyEnter},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("https://a.example/" + strings.Repeat("path/", 30) + "end")})
	fits(t, "input", m.View(), "path/end█")
}

func TestWindowKeepsTheActiveRow(t *testing.T) {
	var rows []string
	for i := range 40 {
		rows = append(rows, fmt.Sprint("row ", i, "."))
	}
	for i := range rows {
		for room := 1; room < 45; room++ {
			got := window(rows, i, i+1, room)
			if len(got) > max(room, 1) || !strings.Contains(strings.Join(got, "\n"), rows[i]) {
				t.Fatalf("row %d in %d lines: %q", i, room, got)
			}
		}
	}
}
