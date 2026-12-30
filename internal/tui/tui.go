// Package tui is the interactive setup of gleann-plugin-docs (`gleann-plugin-docs tui`):
// pick the page parser, see which models are installed, download them and
// register the plugin with gleann. It writes ~/.gleann/docs.json (package config).
package tui

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/engine"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/tesseract"
)

// Hooks are the side effects the screen delegates, so tests can replace them.
type Hooks struct {
	// Install registers the plugin in ~/.gleann/plugins.json.
	Install func() error
	// Download fetches model files into dir (default docparser.EnsureModels).
	Download func(ctx context.Context, dir string, specs []docparser.ModelSpec) error
	// InstallORT fetches libonnxruntime when it is missing (default docparser.InstallORT).
	InstallORT func(ctx context.Context) error
	// Save persists the config (default config.Save).
	Save func(*config.Config) error
	// Update checks for and installs the latest release.
	Update func() error
}

type item int

const (
	itemEngine item = iota
	itemProfile
	itemVLM
	itemDeep
	itemDPI
	itemModels
	itemInstall
	itemUpdate
	itemSave
	itemCount
)

type mode int

const (
	modeMenu mode = iota
	modeLicense
)

type doneMsg struct {
	what string
	err  error
}

// Model is the bubbletea model of the setup screen.
type Model struct {
	cfg      *config.Config
	start    config.Config // cfg as it was opened: a save writes the differences
	hooks    Hooks
	cursor   item
	mode     mode
	busy     bool
	status   string
	saved    bool
	quitting bool

	width, height int // of the terminal, 0 = not known yet
}

// New starts from the stored config (or the defaults).
func New(cfg *config.Config, h Hooks) Model {
	if h.Download == nil {
		h.Download = func(ctx context.Context, dir string, specs []docparser.ModelSpec) error {
			return docparser.EnsureModels(ctx, dir, specs, nil)
		}
	}
	if h.InstallORT == nil {
		h.InstallORT = func(ctx context.Context) error {
			_, err := docparser.InstallORT(ctx, "", nil)
			return err
		}
	}
	if h.Save == nil {
		h.Save = config.Save
	}
	fillDefaults(cfg)
	return Model{cfg: cfg, start: *cfg, hooks: h}
}

// Config returns the settings as edited so far.
func (m Model) Config() *config.Config { return m.cfg }

// Saved reports whether the config was written.
func (m Model) Saved() bool { return m.saved }

func (m Model) Init() tea.Cmd { return nil }

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case doneMsg:
		m.busy = false
		if msg.err != nil {
			m.status = fmt.Sprintf("%s failed: %v", msg.what, msg.err)
		} else {
			m.status = msg.what + " done"
		}
		return m, nil
	case tea.KeyMsg:
		if m.mode == modeLicense {
			return m.updateLicense(msg)
		}
		return m.updateMenu(msg)
	}
	return m, nil
}

func (m Model) updateLicense(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "y" || msg.String() == "Y" {
		m.cfg.IndraLicenseAccepted = true
		m.mode = modeMenu
		// Kept even when the screen is left without saving: the files stay.
		now := config.Load()
		now.IndraLicenseAccepted = true
		if err := m.hooks.Save(now); err != nil {
			m.status = "save failed: " + err.Error()
			return m, nil
		}
		return m.startDownload()
	}
	m.mode = modeMenu
	m.status = "download cancelled: license not accepted"
	return m, nil
}

func (m Model) updateMenu(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.busy {
		if msg.String() == "ctrl+c" {
			m.quitting = true
			return m, tea.Quit
		}
		return m, nil
	}
	switch msg.String() {
	case "ctrl+c", "q", "esc":
		m.quitting = true
		return m, tea.Quit
	case "up", "k":
		m.cursor = (m.cursor + itemCount - 1) % itemCount
	case "down", "j", "tab":
		m.cursor = (m.cursor + 1) % itemCount
	case "left", "h":
		m.change(-1)
	case "right", "l", " ":
		m.change(1)
	case "s":
		return m.save()
	case "enter":
		switch m.cursor {
		case itemModels:
			return m.download()
		case itemInstall:
			if err := m.hooks.Install(); err != nil {
				m.status = "install failed: " + err.Error()
			} else {
				m.status = "registered with gleann (plugins.json)"
			}
		case itemUpdate:
			return m.updatePlugin()
		case itemSave:
			return m.save()
		default:
			m.change(1)
		}
	}
	return m, nil
}

func (m Model) updatePlugin() (tea.Model, tea.Cmd) {
	if m.hooks.Update == nil {
		m.status = "update not configured"
		return m, nil
	}
	m.busy = true
	m.status = "checking and installing update..."
	return m, func() tea.Msg {
		err := m.hooks.Update()
		return doneMsg{what: "update", err: err}
	}
}

// settingKeys maps menu rows to config.Settings fields, which supply the
// values a row steps through and the rules (the same ones the web form and
// `config set` use).
var settingKeys = map[item]string{
	itemEngine: "engine", itemProfile: "ocr_profile", itemVLM: "vlm", itemDeep: "deep_tables", itemDPI: "dpi",
}

// change steps the value under the cursor.
func (m *Model) change(d int) {
	key, ok := settingKeys[m.cursor]
	if !ok {
		return
	}
	reg, next := config.Settings(), *m.cfg
	err := reg.Step(&next, key, d)
	if err == nil {
		err = reg.Validate(&next)
	}
	if err != nil {
		m.status = err.Error()
		return
	}
	fillDefaults(&next)
	*m.cfg = next
}

// fillDefaults spells out the defaults the menu shows.
func fillDefaults(cfg *config.Config) {
	if cfg.Engine == "" {
		cfg.Engine = config.EngineAuto
	}
	if cfg.Profile == "" {
		cfg.Profile = "latin"
	}
}

// merged is the config on disk with the rows changed on this screen, so that
// a setting changed meanwhile (web form, `config set`) is kept.
func (m Model) merged() *config.Config {
	now := config.Load()
	if m.cfg.Engine != m.start.Engine {
		now.Engine = m.cfg.Engine
	}
	if m.cfg.Profile != m.start.Profile {
		now.Profile = m.cfg.Profile
	}
	if m.cfg.VLM != m.start.VLM {
		now.VLM = m.cfg.VLM
	}
	if m.cfg.Deep != m.start.Deep {
		now.Deep = m.cfg.Deep
	}
	now.Deep = now.Deep && now.VLM // deep tables need the VLM
	if m.cfg.DPI != m.start.DPI {
		now.DPI = m.cfg.DPI
	}
	now.IndraLicenseAccepted = now.IndraLicenseAccepted || m.cfg.IndraLicenseAccepted
	now.Completed = true
	return now
}

func (m Model) save() (tea.Model, tea.Cmd) {
	if err := m.hooks.Save(m.merged()); err != nil {
		m.status = "save failed: " + err.Error()
		return m, nil
	}
	m.saved = true
	m.quitting = true
	return m, tea.Quit
}

// needed lists (directory, files) the current choices depend on.
type modelSet struct {
	name  string
	dir   string
	specs []docparser.ModelSpec
}

func (m Model) sets() []modelSet {
	var sets []modelSet
	switch m.cfg.Engine {
	case config.EngineIndra:
		sets = append(sets, modelSet{"Indra OCR", m.cfg.IndraModelDir(), indra.ModelsFor(m.cfg.RemoteIndraStages())})
	case config.EngineOff, config.EngineTesseract: // no models to download
	default:
		if p, err := docparser.ProfileByName(m.cfg.Profile); err == nil {
			name := "Layout + PP-OCR (" + p.Name + ")"
			if len(m.cfg.RemoteStages()) > 0 {
				name += ", local stages"
			}
			sets = append(sets, modelSet{name, m.cfg.ParserModelDir(), docparser.StageModelsFor(p, m.cfg.RemoteStages())})
		}
	}
	if m.cfg.VLM {
		sets = append(sets, modelSet{"Granite-Docling VLM", m.cfg.VLMModelDir(), docparser.VLMModels()})
	}
	return sets
}

func (s modelSet) missing() (n int, bytes int64) {
	for _, sp := range s.specs {
		if docparser.VerifyModel(s.dir, sp) != nil {
			n++
			bytes += sp.Size
		}
	}
	return
}

// needsORT reports whether the selected engine runs a model on a local ONNX
// Runtime session: not when every stage runs on the remote inference server.
func (m Model) needsORT() bool {
	if m.cfg.Engine == config.EngineIndra {
		return indra.NeedsONNXRuntimeFor(m.cfg.RemoteIndraStages())
	}
	return docparser.NeedsONNXRuntimeFor(m.cfg.RemoteStages())
}

func (m Model) download() (tea.Model, tea.Cmd) {
	if m.cfg.Engine == config.EngineIndra && !m.cfg.IndraLicenseAccepted {
		if n, _ := (modelSet{dir: m.cfg.IndraModelDir(), specs: indra.Models()}).missing(); n > 0 {
			m.mode = modeLicense
			return m, nil
		}
	}
	return m.startDownload()
}

func (m Model) startDownload() (tea.Model, tea.Cmd) {
	var todo []modelSet
	for _, s := range m.sets() {
		if n, _ := s.missing(); n > 0 {
			todo = append(todo, s)
		}
	}
	_, ortErr := m.cfg.FindORTLibrary()
	needORT := ortErr != nil && docparser.ORTDownloadSupported() && m.needsORT()
	if len(todo) == 0 && !needORT {
		m.status = "everything is installed"
		return m, nil
	}
	m.busy = true
	m.status = "downloading..."
	dl := m.hooks.Download
	installORT := m.hooks.InstallORT
	return m, func() tea.Msg {
		if needORT {
			if err := installORT(context.Background()); err != nil {
				return doneMsg{"download of onnxruntime", err}
			}
		}
		for _, s := range todo {
			if err := dl(context.Background(), s.dir, s.specs); err != nil {
				return doneMsg{"download of " + s.name, err}
			}
		}
		return doneMsg{what: "download"}
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

type itemMeta struct {
	icon  string
	title string
	value string
	desc  string
}

// label is the name of a row in the settings registry, so that Setup, Settings
// and the web form call it the same.
func label(it item) string {
	if f, ok := config.Settings().Field(settingKeys[it]); ok {
		return f.Label
	}
	return ""
}

// vlmHint says when the VLM is on but reads nothing: PP-OCR and Indra take the
// scanned pages beyond the page budget, which is 0 unless it is raised.
func (m Model) vlmHint() string {
	c := m.cfg
	if c.VLM && c.VLMMaxPages == 0 && !c.ForceVLM && c.Engine != config.EngineOff && c.Engine != config.EngineTesseract {
		return "reads no page while the page parser is installed: raise \"VLM page budget\" in Settings"
	}
	return "vision model for dense, complex pages and layouts"
}

func (m Model) itemsMeta() [itemCount]itemMeta {
	dpi := m.cfg.DPI
	if dpi == 0 {
		dpi = 150
	}
	deepVal := onOff(m.cfg.Deep)
	deepDesc := "Table extraction with cell-level bounding boxes"
	if !m.cfg.VLM {
		deepVal = "off"
		deepDesc = "Table structure extraction (requires Granite VLM)"
	}
	return [itemCount]itemMeta{
		itemEngine: {
			icon:  "⚙ ",
			title: label(itemEngine),
			value: m.cfg.Engine,
			desc:  engineHint(m.cfg.Engine),
		},
		itemProfile: {
			icon:  "🔤",
			title: label(itemProfile),
			value: m.cfg.Profile,
			desc:  "Script of the documents (latin covers Turkish; chinese)",
		},
		itemVLM: {
			icon:  "👁 ",
			title: label(itemVLM),
			value: onOff(m.cfg.VLM),
			desc:  m.vlmHint(),
		},
		itemDeep: {
			icon:  "📊",
			title: label(itemDeep),
			value: deepVal,
			desc:  deepDesc,
		},
		itemDPI: {
			icon:  "🔍",
			title: label(itemDPI),
			value: fmt.Sprintf("%d dpi", dpi),
			desc:  "Rasterization resolution (150 = fast, 200 = balanced, 300 = crisp)",
		},
		itemModels: {
			icon:  "⬇ ",
			title: "Download models",
			value: "enter to fetch",
			desc:  "Verify & download missing ONNX/VLM model weights",
		},
		itemInstall: {
			icon:  "🔌",
			title: "Register with gleann",
			value: "enter to register",
			desc:  "Add the plugin to plugins.json",
		},
		itemUpdate: {
			icon:  "⬆ ",
			title: "Update",
			value: "enter to update",
			desc:  "Check for and install latest release from GitHub",
		},
		itemSave: {
			icon:  "💾",
			title: "Save & Exit",
			value: "enter or 's'",
			desc:  "Save the settings and return to the menu",
		},
	}
}

func engineHint(e string) string {
	switch e {
	case config.EngineAuto:
		return "layout + PP-OCR when installed"
	case config.EnginePaddle:
		return "layout + PP-OCR, downloads what is missing"
	case config.EngineIndra:
		return "Indra OCR, CPU, ~0.5 s/page; weights have their own license"
	case config.EngineTesseract:
		return "external tesseract command (set the languages under Settings)"
	case config.EngineOff:
		return "text layers and Office files only"
	}
	return ""
}

func (m Model) View() string {
	scr := screen{width: m.width, height: m.height, logo: Logo(), active: int(m.cursor),
		head: SubtitleStyle.MarginBottom(0).Render("  Local document extraction & OCR companion for gleann") + "\n" +
			DescStyle.PaddingLeft(2).Render(clip("Config: "+config.Path(), m.width-2)) + "\n\n"}
	text := lipgloss.NewStyle().PaddingLeft(2)

	if m.mode == modeLicense {
		scr.rows = []string{WarnBadge.Render("  ⚠ License Confirmation (Indra Models)") + "\n\n" +
			wrap(text, indra.License, cmp.Or(m.width, 80)) + "\n\n  Download the Indra models (~9 MB)? [y/N] "}
		scr.active = 0
		return scr.render()
	}

	items := m.itemsMeta()
	for i, it := range items {
		if item(i) == m.cursor {
			scr.rows = append(scr.rows, ActiveItemStyle.Render(fmt.Sprintf("▸ %s %-20s %s", it.icon, it.title, ValueBadgeActive.Render("["+it.value+"]")))+"\n"+
				wrap(ActiveDescStyle.PaddingLeft(4), it.desc, m.width))
		} else {
			scr.rows = append(scr.rows, NormalItemStyle.Render(fmt.Sprintf("%s %-20s %s", it.icon, it.title, ValueBadgeNormal.Render("["+it.value+"]")))+"\n"+
				wrap(DescStyle, it.desc, m.width))
		}
	}

	// The state of the files goes with the last row, so that it scrolls into
	// view with it.
	var b strings.Builder
	line := func(s string) { b.WriteString(wrap(text, s, m.width) + "\n") }
	b.WriteString("\n\n" + SectionHeaderStyle.MarginTop(0).Render("  📦 Installed models & runtime") + "\n")

	if !m.needsORT() && m.cfg.LocalFallback() != nil {
		// Only an outage of the server runs a model here: the runtime matters for the local fallback alone.
		if _, err := m.cfg.FindORTLibrary(); err != nil {
			line(WarnBadge.Render("⚠ missing ") + "libonnxruntime" + DescStyle.Render(" (every stage runs on the inference server; needed only for the local fallback)"))
		} else {
			line(SuccessBadge.Render("✓ ok      ") + "libonnxruntime" + DescStyle.Render(" (every stage runs on the inference server; used only by the local fallback)"))
		}
	} else if !m.needsORT() {
		line(SuccessBadge.Render("✓ ok      ") + "libonnxruntime not needed" + DescStyle.Render(" (every stage runs on the inference server)"))
	} else if _, err := m.cfg.FindORTLibrary(); err != nil {
		line(WarnBadge.Render("⚠ missing ") + "libonnxruntime" + DescStyle.Render(" ("+err.Error()+")"))
	} else {
		line(SuccessBadge.Render("✓ ok      ") + "libonnxruntime")
	}

	if m.cfg.Engine == config.EngineTesseract {
		if p, err := tesseract.Locate(m.cfg.Tesseract); err != nil {
			line(WarnBadge.Render("⚠ missing ") + "tesseract" + DescStyle.Render(" ("+tesseract.InstallHint+")"))
		} else {
			line(SuccessBadge.Render("✓ ok      ") + "tesseract " + DescStyle.Render(p))
		}
	}

	for _, t := range engine.SystemTools() {
		if t.OK {
			line(SuccessBadge.Render("✓ ok      ") + t.Name)
		} else {
			line(WarnBadge.Render("⚠ missing ") + t.Name + DescStyle.Render(" (for "+t.NeededFor+"): "+t.Hint()))
		}
	}

	sets := m.sets()
	if len(sets) == 0 {
		line(DescStyle.Render("no additional models needed for current engine"))
	}
	for _, s := range sets {
		if n, bytes := s.missing(); n == 0 {
			line(SuccessBadge.Render("✓ ok      ") + s.name)
		} else {
			line(WarnBadge.Render("⚠ missing ") + fmt.Sprintf("%-28s (%d files, %.1f MB)", s.name, n, float64(bytes)/1e6))
		}
	}

	if f := m.cfg.LocalFallback(); f != nil {
		install := "gleann-plugin-docs models download"
		if f.Indra {
			install += " --indra"
		}
		if f.Ready() {
			line(SuccessBadge.Render("✓ ok      ") + "local fallback" + DescStyle.Render(" (fallback: ready; used if the inference server is unavailable)"))
		} else {
			line(WarnBadge.Render("⚠ missing ") + "local fallback" + DescStyle.Render(" (fallback: missing "+strings.Join(f.Missing, ", ")+"; `"+install+"` installs it, nothing is downloaded by itself)"))
		}
	}

	scr.rows[len(scr.rows)-1] += strings.TrimSuffix(b.String(), "\n")

	foot := "\n"
	if m.status != "" {
		foot += wrap(ActiveDescStyle, "ℹ "+m.status, m.width) + "\n"
	}
	hint := "  ↑/↓ navigate • ←/→ change • enter select • s save • esc back without saving"
	if m.busy {
		hint = "  please wait • ctrl+c stop and go back"
	}
	scr.foot = foot + StatusBarStyle.MarginTop(0).Render(clip(hint, m.width))
	return scr.render()
}

// Run shows the setup screen and returns the config and whether it was saved.
func Run(h Hooks) (*config.Config, bool, error) {
	final, err := tea.NewProgram(New(config.Load(), h)).Run()
	if err != nil {
		return nil, false, err
	}
	m := final.(Model)
	return m.Config(), m.Saved(), nil
}

// RunApp starts the full interactive TUI application loop with the home menu.
func RunApp(port int) error {
	for {
		home := NewHomeModel()
		p := tea.NewProgram(home, tea.WithAltScreen())
		result, err := p.Run()
		if err != nil {
			return fmt.Errorf("home screen: %w", err)
		}
		h := result.(HomeModel)
		if h.Quitting() {
			return nil
		}

		switch h.Chosen() {
		case ScreenSetup:
			if err := runSetupWizard(port); err != nil {
				return err
			}
		case ScreenConvert:
			runConvert()
		case ScreenServe:
			runServeToggle(port)
		case ScreenModels:
			runModelsCheck(h.Config())
		case ScreenUpdate:
			runSubcommand("update")
		case ScreenInstall:
			runSubcommand("install")
		case ScreenUninstall:
			runUninstall()
		case ScreenSettings:
			if _, err := tea.NewProgram(NewSettingsModel(), tea.WithAltScreen()).Run(); err != nil {
				return fmt.Errorf("settings: %w", err)
			}
		}
	}
}

func runSetupWizard(port int) error {
	cfg := config.Load()
	// The Setup screen stays on while these run, so their output must not go
	// to the terminal; the screen reports the outcome on its status line.
	h := Hooks{
		Install: func() error { return runQuiet("install") },
		Update:  func() error { return runQuiet("update") },
	}
	m := New(cfg, h)
	if _, err := tea.NewProgram(m, tea.WithAltScreen()).Run(); err != nil {
		return fmt.Errorf("setup: %w", err)
	}
	return nil
}

// runQuiet runs another gleann-plugin-docs command without the terminal and
// returns its last output lines as the error when it fails.
func runQuiet(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	out, err := exec.Command(exe, args...).CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 2 {
			lines = lines[len(lines)-2:]
		}
		return fmt.Errorf("%v: %s", err, strings.Join(lines, " / "))
	}
	return nil
}

func runSubcommand(args ...string) {
	runSelf(args...)
	waitForEnter()
}

// runSelf runs another gleann-plugin-docs command in this terminal.
func runSelf(args ...string) {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := runForeground(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "\n%v\n", err)
	}
}

func waitForEnter() {
	fmt.Println("\nPress enter to return to menu...")
	readLine(os.Stdin)
}

// readLine reads one line of the terminal, spaces included.
func readLine(in io.Reader) string {
	line, _ := bufio.NewReader(in).ReadString('\n')
	return strings.TrimSpace(line)
}

// runConvert asks for a file and converts it.
func runConvert() {
	fmt.Print("Document to convert (empty = back): ")
	path := typedPath(readLine(os.Stdin))
	if path == "" {
		return
	}
	runSubcommand("convert", path)
}

// typedPath turns what a user typed, pasted or dropped on the terminal into a
// path: quotes around it go, a leading ~ is the home directory, and the result
// is absolute, so that a name starting with "-" is no flag.
func typedPath(s string) string {
	if n := len(s); n > 1 && (s[0] == '\'' || s[0] == '"') && s[n-1] == s[0] {
		s = s[1 : n-1]
	}
	if s == "" {
		return ""
	}
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			s = filepath.Join(home, s[1:])
		}
	}
	if abs, err := filepath.Abs(s); err == nil {
		return abs
	}
	return s
}

// runModelsCheck verifies the model files the current settings use.
func runModelsCheck(cfg *config.Config) {
	checks := modelChecks(cfg)
	if len(checks) == 0 {
		fmt.Printf("\nThe page parser %q needs no model files.\n", cfg.Engine)
	}
	for _, args := range checks {
		fmt.Printf("\n%s\n", strings.Join(args, " "))
		runSelf(args...)
	}
	fmt.Println("\nSetup -> Download models installs what is missing.")
	waitForEnter()
}

// modelChecks lists the `models verify` commands for the sets cfg uses.
func modelChecks(cfg *config.Config) [][]string {
	var out [][]string
	ppocr := []string{"models", "verify", "--profile", cmp.Or(cfg.Profile, "latin")}
	switch cfg.Engine {
	case config.EngineOff, config.EngineTesseract:
	case config.EngineIndra:
		out = append(out, []string{"models", "verify", "--indra"})
	default:
		out = append(out, ppocr)
		if cfg.PreferIndra && cfg.IndraLicenseAccepted && cfg.Engine != config.EnginePaddle {
			out = append(out, []string{"models", "verify", "--indra"})
		}
	}
	if cfg.VLM {
		out = append(out, []string{"models", "verify", "--vlm"})
	}
	return out
}

// confirm asks a yes/no question; anything but yes is no.
func confirm(in io.Reader, question string) bool {
	fmt.Print(question + " [y/N] ")
	a := strings.ToLower(readLine(in))
	return a == "y" || a == "yes"
}

// runUninstall removes the plugin from gleann after asking, and offers to stop
// the background server, which would go on running.
func runUninstall() {
	fmt.Println("\nThis removes the plugin from gleann (plugins.json).\nThe settings, the models and the program stay.")
	if !confirm(os.Stdin, "Remove it?") {
		return
	}
	runSelf("uninstall")
	if ServeEnabled() && confirm(os.Stdin, "The background plugin server is running. Stop and disable it?") {
		if err := DisableServe(); err != nil {
			fmt.Printf("✗ Error: %v\n", err)
		} else {
			fmt.Println("✓ Plugin server stopped; it will no longer start at login.")
		}
	}
	waitForEnter()
}

// runForeground runs cmd in this terminal. Ctrl+C reaches the whole
// foreground process group, so while cmd runs this process ignores it: the
// key stops the command and the menu comes back instead of closing.
func runForeground(cmd *exec.Cmd) error {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	return cmd.Run()
}
