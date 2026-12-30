// Package config stores the plugin's settings in ~/.gleann/docs.json, the way
// gleann-plugin-sound keeps ~/.gleann/sound.json. `gleann-plugin-docs tui`
// writes it; Apply turns it into the GLEANN_DOCLING_* variables the engine
// reads. A variable that is already set wins over the file.
package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tevfik/gleann-plugin-docs/internal/datadir"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/tesseract"
)

// ConfigEnv overrides the config file location (used by tests).
const ConfigEnv = "GLEANN_DOCS_CONFIG"

// Page parser engines for scanned pages and images.
const (
	EngineAuto   = "auto"   // layout model + PP-OCR when installed (the default)
	EnginePaddle = "paddle" // layout model + PP-OCR, downloaded when missing
	EngineIndra  = "indra"  // Datalab Indra OCR models
	EngineOff    = "off"    // no ONNX page parser

	// EngineTesseract reads scanned pages and images with the external
	// tesseract command (languages: TesseractLangs).
	EngineTesseract = "tesseract"
)

// Engines lists the valid Engine values in menu order.
var Engines = []string{EngineAuto, EnginePaddle, EngineIndra, EngineTesseract, EngineOff}

// Profiles lists the valid PP-OCR profiles.
var Profiles = []string{"latin", "chinese"}

// Config is the persisted setting set. Zero values mean "default".
type Config struct {
	Engine  string `json:"engine,omitempty"`      // one of Engines
	Profile string `json:"ocr_profile,omitempty"` // PP-OCR profile: latin | chinese
	DPI     int    `json:"dpi,omitempty"`         // PDF rasterisation DPI (72..600)
	VLM     bool   `json:"vlm,omitempty"`         // use the Granite-Docling VLM for scanned pages
	Deep    bool   `json:"deep_tables,omitempty"` // send tables to the VLM (needs VLM)

	// VLM tuning: how many scanned pages of a document the VLM reads before
	// the ONNX parser takes over (0 = none while the parser is installed),
	// whether every page goes to the VLM, and the CPU threads it uses
	// (0 = half the cores, at least 4).
	VLMMaxPages int  `json:"vlm_max_pages,omitempty"`
	ForceVLM    bool `json:"force_vlm,omitempty"`
	Threads     int  `json:"threads,omitempty"`

	// TesseractLangs are the languages the tesseract engine reads, joined by
	// '+' (empty = eng).
	TesseractLangs string `json:"tesseract_langs,omitempty"`

	// Remote inference: with InferURL set, the layout and OCR models run on a
	// server that speaks the Open Inference Protocol (see README.md). The token
	// is a credential: it is kept at mode 0600, shown as ****** and exported
	// to nothing.
	InferURL            string `json:"infer_url,omitempty"`
	InferStages         string `json:"infer_stages,omitempty"` // layout,det,rec subset (empty = all three)
	InferToken          string `json:"infer_token,omitempty"`
	InferTokenFile      string `json:"infer_token_file,omitempty"`
	InferAuthHeader     string `json:"infer_auth_header,omitempty"`
	InferAllowPlaintext bool   `json:"infer_allow_plaintext,omitempty"`
	InferBinary         bool   `json:"infer_binary,omitempty"`
	InferModelLayout    string `json:"infer_model_layout,omitempty"`
	InferModelDet       string `json:"infer_model_det,omitempty"`
	InferModelRec       string `json:"infer_model_rec,omitempty"`
	// The Indra engine's stages (infer_stages names indra_det, indra_rec, indra_order): model names, the
	// recogniser's character set (auto, full, tr-en) and the most lines of one reading-order request.
	InferModelIndraDet   string `json:"infer_model_indra_det,omitempty"`
	InferModelIndraRec   string `json:"infer_model_indra_rec,omitempty"`
	InferModelIndraOrder string `json:"infer_model_indra_order,omitempty"`
	InferIndraClasses    string `json:"infer_indra_classes,omitempty"` // "" = auto
	// InferFallback is what a stage does when the inference server is unavailable: "" or "local" runs it on the
	// local model when that is installed, "error" fails the conversion with a 503.
	InferFallback string `json:"infer_fallback,omitempty"`
	// InferFallbackIdle is how long an idle local fallback model stays loaded: "" = 10m, "0" = until the plugin
	// stops, else a duration such as 30s or 10m.
	InferFallbackIdle    string `json:"infer_fallback_idle,omitempty"`
	InferIndraOrderLines int    `json:"infer_indra_order_lines,omitempty"` // 0 = 256
	InferTimeout         int    `json:"infer_timeout,omitempty"`           // seconds per call (0 = 60)
	InferMaxInflight     int    `json:"infer_max_inflight,omitempty"`      // concurrent calls (0 = 4)
	InferMaxResponseMB   int    `json:"infer_max_response_mb,omitempty"`   // cap on a response (0 = 256)

	// ScanTextCoverage is the share of a PDF page that the text blocks of its layer may cover while the page,
	// under a page-sized picture, is still read as a scan (0 = 0.10). See ONNX_BACKEND.md.
	ScanTextCoverage float64 `json:"scan_text_coverage,omitempty"`

	// Offline never downloads missing models.
	Offline bool `json:"offline,omitempty"`

	// Paths that override the lookups (empty = the default).
	ORTLib       string `json:"ort_lib,omitempty"`       // libonnxruntime
	SOffice      string `json:"soffice,omitempty"`       // LibreOffice soffice, for .doc/.ppt/.xls
	Tesseract    string `json:"tesseract,omitempty"`     // tesseract executable, for the tesseract engine
	ParserModels string `json:"parser_models,omitempty"` // layout + PP-OCR models
	VLMModels    string `json:"vlm_models,omitempty"`    // Granite-Docling VLM
	IndraModels  string `json:"indra_models,omitempty"`  // Indra OCR models

	// IndraLicenseAccepted records that the user confirmed the Indra weights' license.
	IndraLicenseAccepted bool `json:"indra_license_accepted,omitempty"`
	// PreferIndra lets engine=auto try installed Indra weights before Layout + PP-OCR
	// once IndraLicenseAccepted is true.
	PreferIndra bool `json:"prefer_indra,omitempty"`

	Completed bool `json:"completed"`

	// keyTouched records that the key was set in this edit, so that moving the
	// address keeps a key the user just entered (see dropKeyOnMove).
	keyTouched bool
}

// Redacted is what is shown in place of a key.
const Redacted = "******"

// MarshalJSON hides the key: a Config marshalled by accident (`config show`, a
// log line, the settings revision) never carries it. Save writes the file with
// persistJSON instead.
func (c Config) MarshalJSON() ([]byte, error) {
	type plain Config
	p := plain(c)
	if p.InferToken != "" {
		p.InferToken = Redacted
	}
	return json.Marshal(p)
}

// persistJSON is the file form: the same as MarshalJSON but with the key.
func (c *Config) persistJSON() ([]byte, error) {
	type plain Config
	return json.MarshalIndent((*plain)(c), "", "  ")
}

// KeyDropNotice returns the text to show when an edit that moved the remote
// inference address removed the saved key, or left a key file in place that
// will follow the move ("" when neither).
func KeyDropNotice(before, after *Config) string {
	if before.InferURL != "" && before.InferToken != "" && after.InferToken == "" && !oip.SameServer(before.InferURL, after.InferURL) {
		return "The remote inference address changed, so the saved key was removed: it may not belong to the new server. Enter the key for the new server."
	}
	if before.InferURL != "" && after.InferURL != "" && !oip.SameServer(before.InferURL, after.InferURL) &&
		(after.InferTokenFile != "" || strings.TrimSpace(os.Getenv(docparser.InferTokenFileEnv)) != "") {
		return "The remote inference address changed, but a key file is configured (infer_token_file) and will be sent to the new server: " +
			"it is not removed with the address. Check that the file holds the key for the new server."
	}
	return ""
}

// dropKeyOnMove removes the saved key from c when c moves the remote inference
// address to another server and the key was not set in the same edit. Two
// spellings of one address (case, default port, trailing slash) are the same
// server and keep the key; anything unclear counts as a move, and so does
// clearing the address (otherwise A -> none -> B would carry A's key to B). A
// key saved before any address was set belongs to no server and stays. It
// reports whether it dropped the key. old is the config on disk.
func dropKeyOnMove(old, c *Config) bool {
	if c.InferToken == "" || c.keyTouched || old.InferURL == "" || oip.SameServer(old.InferURL, c.InferURL) {
		return false
	}
	c.InferToken = ""
	return true
}

// Path returns the config file location.
func Path() string {
	if p := os.Getenv(ConfigEnv); p != "" {
		return p
	}
	return datadir.Path("docs.json")
}

// Load reads the config; a missing or unreadable file gives the defaults.
func Load() *Config {
	c, _ := read()
	return c
}

// read is Load with the reason why the file, or a value in it, could not be
// used (nil for a missing file).
func read() (*Config, error) {
	c := &Config{}
	data, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err // the message is shown by /health: no path
		}
		return c, fmt.Errorf("the file cannot be read: %w", err)
	}
	err = json.Unmarshal(data, c)
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &te):
		err = fmt.Errorf("%s is not used: JSON %s instead of %s", te.Field, te.Value, te.Type)
	case err != nil:
		err = fmt.Errorf("the file is not valid JSON, so none of its settings are used: %w", err)
	}
	return c, err
}

// Check returns why the settings file, or a part of it, is not used; nil when
// there is nothing to report.
func Check() error {
	c, err := read()
	if err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return fmt.Errorf("none of the settings in the file are used: %w", err)
	}
	rest := *c
	rest.IndraLicenseAccepted = false // may be all there is: accepted in Setup, which was then left
	if !c.Completed && rest != (Config{}) {
		return errors.New(`none of the settings in the file are used: "completed" is not true`)
	}
	return nil
}

// privateError is a validation failure whose text may name an address.
type privateError struct {
	key string
	err error
}

func (e *privateError) Error() string { return e.key + ": " + e.err.Error() }
func (e *privateError) Unwrap() error { return e.err }

// PublicText is the text of an error of Check for /health, which needs no
// token: a setting that may hold an address is only named.
func PublicText(err error) string {
	if err == nil {
		return ""
	}
	var pe *privateError
	if errors.As(err, &pe) {
		return strings.Replace(err.Error(), pe.Error(), pe.key+" is not valid (the plugin's log says why)", 1)
	}
	return err.Error()
}

// inferURL is the address in effect: the environment's, else the file's. The
// other infer_* settings of the file go with either.
func (c *Config) inferURL() string {
	if v := strings.TrimSpace(os.Getenv(docparser.InferURLEnv)); v != "" {
		return v
	}
	return c.InferURL
}

// Validate rejects values the engine would silently ignore.
func (c *Config) Validate() error {
	if c.Engine != "" && !contains(Engines, c.Engine) {
		return fmt.Errorf("engine %q: want one of %v", c.Engine, Engines)
	}
	if c.Profile != "" && !contains(Profiles, c.Profile) {
		return fmt.Errorf("ocr_profile %q: want one of %v", c.Profile, Profiles)
	}
	if c.DPI != 0 && (c.DPI < 72 || c.DPI > 600) {
		return fmt.Errorf("dpi %d: want 72..600", c.DPI)
	}
	if c.TesseractLangs != "" {
		if err := tesseract.ValidLangs(c.TesseractLangs); err != nil {
			return fmt.Errorf("tesseract_langs: %w", err)
		}
	}
	if c.VLMMaxPages < 0 || c.Threads < 0 {
		return fmt.Errorf("vlm_max_pages and threads must not be negative")
	}
	if c.ScanTextCoverage != 0 && !(c.ScanTextCoverage > 0 && c.ScanTextCoverage < 1) {
		return fmt.Errorf("scan_text_coverage %v: want a number between 0 and 1 (0 = the default)", c.ScanTextCoverage)
	}
	return c.validateInfer()
}

// validateInfer checks the remote inference settings the way the engine reads them.
func (c *Config) validateInfer() error {
	if _, err := docparser.ParseFallbackIdle(c.InferFallbackIdle); err != nil {
		return fmt.Errorf("infer_fallback_idle %q: %w", c.InferFallbackIdle, err)
	}
	if _, err := docparser.ParseFallback(c.InferFallback); err != nil {
		return fmt.Errorf("infer_fallback %q: %w", c.InferFallback, err)
	}
	if c.inferURL() == "" {
		if c.InferStages != "" {
			return fmt.Errorf("infer_stages needs infer_url")
		}
		return nil
	}
	if c.InferStages != "" {
		stages, err := docparser.ParseStages(c.InferStages)
		if err != nil {
			return fmt.Errorf("infer_stages: %w", err)
		}
		if profile, _ := docparser.ProfileByName(c.Profile); profile.Dict == nil && contains(stages, docparser.StageRec) {
			return fmt.Errorf("the %s profile cannot use a remote recogniser: its character list is inside the model", profile.Name)
		}
	} else if profile, _ := docparser.ProfileByName(c.Profile); profile.Dict == nil {
		return fmt.Errorf("the %s profile cannot use a remote recogniser: its character list is inside the model; set infer_stages to det,layout or use the latin profile", profile.Name)
	}
	for key, v := range map[string]string{"infer_model_layout": c.InferModelLayout, "infer_model_det": c.InferModelDet, "infer_model_rec": c.InferModelRec,
		"infer_model_indra_det": c.InferModelIndraDet, "infer_model_indra_rec": c.InferModelIndraRec, "infer_model_indra_order": c.InferModelIndraOrder} {
		if v == "" {
			continue
		}
		if _, err := oip.ParseModelRef(v); err != nil {
			return &privateError{key, err}
		}
	}
	for key, n := range map[string]struct{ v, lo, hi int }{
		"infer_timeout": {c.InferTimeout, 1, 900}, "infer_max_inflight": {c.InferMaxInflight, 1, 64}, "infer_max_response_mb": {c.InferMaxResponseMB, 1, 4096},
		"infer_indra_order_lines": {c.InferIndraOrderLines, 2, 100000},
	} {
		if n.v != 0 && (n.v < n.lo || n.v > n.hi) {
			return fmt.Errorf("%s %d: want %d..%d", key, n.v, n.lo, n.hi)
		}
	}
	switch c.InferIndraClasses {
	case "", "auto", "full", "tr-en":
	default:
		return fmt.Errorf("infer_indra_classes %q: want auto, full or tr-en", c.InferIndraClasses)
	}
	if err := oip.ValidAuthHeader(c.InferAuthHeader); err != nil {
		return &privateError{"infer_auth_header", err}
	}
	if c.InferURL == "" {
		return nil // the engine checks and reports the address of the environment
	}
	// New checks the address, the header name and the plaintext rule without contacting the server.
	if _, err := oip.New(oip.Options{BaseURL: c.InferURL, Token: c.InferToken, AuthHeader: c.InferAuthHeader, AllowPlaintext: c.InferAllowPlaintext}); err != nil {
		return &privateError{"infer_url", err}
	}
	return nil
}

// Save writes the config atomically with mode 0600 (it may hold a key). When
// the remote inference address moves to another server, the saved key is
// dropped first (see dropKeyOnMove); c shows that. A file that could not be
// read in full is kept as <path>.bad: c lacks the settings it held.
func Save(c *Config) error {
	old, readErr := read()
	dropKeyOnMove(old, c)
	c.keyTouched = false
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := c.persistJSON()
	if err != nil {
		return err
	}
	path := Path()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp") // created 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if readErr != nil {
		if err := os.Rename(path, path+".bad"); err != nil {
			return fmt.Errorf("the settings file is damaged and cannot be set aside: %w", err)
		}
		log.Printf("[warning] %s was not valid; it is kept as %s.bad", path, path)
	}
	return os.Rename(tmp, path)
}

// Env returns the environment variables the config stands for.
func (c *Config) Env() map[string]string {
	env := map[string]string{}
	switch c.Engine {
	case EngineIndra:
		env["GLEANN_DOCLING_ONNX_ENGINE"] = "indra"
	case EnginePaddle:
		env["GLEANN_DOCLING_ONNX"] = "1"
	case EngineTesseract:
		env["GLEANN_DOCLING_ONNX_ENGINE"] = "tesseract"
	case EngineOff:
		env["GLEANN_DOCLING_ONNX"] = "0"
	}
	if c.PreferIndra && c.IndraLicenseAccepted && (c.Engine == "" || c.Engine == EngineAuto) {
		env["GLEANN_DOCLING_PREFER_INDRA"] = "1"
	}
	if c.TesseractLangs != "" {
		env[tesseract.LangsEnv] = c.TesseractLangs
	}
	if c.Profile != "" {
		env["GLEANN_DOCLING_OCR_PROFILE"] = c.Profile
	}
	if c.DPI != 0 {
		env["GLEANN_DOCLING_DPI"] = fmt.Sprint(c.DPI)
	}
	if c.Completed {
		env["GLEANN_DOCLING_VLM"] = boolEnv(c.VLM)
		env["GLEANN_DOCLING_ONNX_DEEP"] = boolEnv(c.VLM && c.Deep)
	}
	if c.VLM && c.VLMMaxPages > 0 {
		env["GLEANN_DOCLING_VLM_MAX_PAGES"] = fmt.Sprint(c.VLMMaxPages)
	}
	if c.VLM && c.ForceVLM {
		env["GLEANN_DOCLING_FORCE_VLM"] = "1"
	}
	if c.Threads > 0 {
		env["GLEANN_DOCLING_THREADS"] = fmt.Sprint(c.Threads)
	}
	if c.Offline {
		env["GLEANN_DOCPARSER_OFFLINE"] = "1"
	}
	if c.ScanTextCoverage > 0 {
		env["GLEANN_DOCS_SCAN_TEXT_COVERAGE"] = strconv.FormatFloat(c.ScanTextCoverage, 'g', -1, 64)
	}
	// The key is never exported: children inherit the environment.
	if c.inferURL() != "" {
		for name, v := range map[string]string{
			docparser.InferURLEnv: c.InferURL, docparser.InferStagesEnv: c.InferStages,
			docparser.InferTokenFileEnv: c.InferTokenFile, docparser.InferAuthHeaderEnv: c.InferAuthHeader,
			docparser.InferModelLayoutEnv: c.InferModelLayout, docparser.InferModelDetEnv: c.InferModelDet, docparser.InferModelRecEnv: c.InferModelRec,
			docparser.InferModelIndraDetEnv: c.InferModelIndraDet, docparser.InferModelIndraRecEnv: c.InferModelIndraRec,
			docparser.InferModelIndraOrderEnv: c.InferModelIndraOrder, docparser.InferIndraClassesEnv: c.InferIndraClasses,
			docparser.InferFallbackEnv: c.InferFallback, docparser.InferFallbackIdleEnv: c.InferFallbackIdle,
		} {
			if v != "" {
				env[name] = v
			}
		}
		// A key file belongs to the address saved with it, like a saved key.
		if !oip.SameServer(c.InferURL, c.inferURL()) {
			delete(env, docparser.InferTokenFileEnv)
		}
		if c.InferAllowPlaintext {
			env[docparser.InferAllowPlainEnv] = "1"
		}
		if c.InferBinary {
			env[docparser.InferBinaryEnv] = "1"
		}
		for name, n := range map[string]int{docparser.InferTimeoutEnv: c.InferTimeout, docparser.InferMaxInflightEnv: c.InferMaxInflight, docparser.InferMaxResponseEnv: c.InferMaxResponseMB, docparser.InferIndraOrderLinesEnv: c.InferIndraOrderLines} {
			if n > 0 {
				env[name] = fmt.Sprint(n)
			}
		}
	}
	for name, path := range map[string]string{
		"GLEANN_ORT_LIB": c.ORTLib, "GLEANN_SOFFICE": c.SOffice, tesseract.BinEnv: c.Tesseract, "GLEANN_DOCPARSER_MODELS": c.ParserModels,
		"GLEANN_DOCLING_MODELS": c.VLMModels, "GLEANN_INDRA_MODELS": c.IndraModels,
	} {
		if path != "" {
			env[name] = path
		}
	}
	return env
}

// lookup reads a variable as the engine will see it: the environment first,
// then what this config stands for.
func (c *Config) lookup(name string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return c.Env()[name]
}

// RemoteStages names the stages that run on a remote inference server under
// the effective settings (the environment first, then this config), for the
// setup screens: with all three remote, no ONNX Runtime and no .onnx model is needed.
func (c *Config) RemoteStages() []string { return docparser.RemoteStagesFromEnv(c.lookup) }

// RemoteIndraStages names the Indra stages that run on a remote inference server under the effective settings.
func (c *Config) RemoteIndraStages() []string { return docparser.IndraStagesFromEnv(c.lookup) }

// ParserModelDir, VLMModelDir and IndraModelDir are where the engine looks for
// the models under the effective settings, also in a process that did not Apply
// them (the setup screen).
func (c *Config) ParserModelDir() string {
	return cmp.Or(c.lookup(docparser.ModelDirEnv), docparser.ModelDir())
}
func (c *Config) VLMModelDir() string {
	return cmp.Or(c.lookup(docparser.VLMModelDirEnv), docparser.VLMModelDir())
}
func (c *Config) IndraModelDir() string {
	return cmp.Or(c.lookup(indra.ModelDirEnv), indra.ModelDir())
}

// FindORTLibrary is docparser.FindORTLibrary under the effective settings.
func (c *Config) FindORTLibrary() (string, error) {
	if p := c.lookup(docparser.LibEnv); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("%s is not there (ort_lib or %s)", p, docparser.LibEnv)
		}
		return p, nil
	}
	return docparser.FindORTLibrary()
}

// Apply exports Env for every variable that is not set yet and returns the
// names it set. It does nothing for a config the TUI never completed or that
// is not valid; Check says so.
func Apply() []string {
	c := Load()
	if !c.Completed || c.Validate() != nil {
		return nil
	}
	var set []string
	for k, v := range c.Env() {
		if _, ok := os.LookupEnv(k); !ok {
			_ = os.Setenv(k, v)
			set = append(set, k)
		}
	}
	return set
}

func boolEnv(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
