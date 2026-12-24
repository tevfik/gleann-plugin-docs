package docparser

import (
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// Environment variables of the remote inference settings. The settings file
// and the settings API set the same values (see internal/config); a variable
// that is set wins over the file. The token has no variable that config.Apply
// exports (children would inherit it): the engine reads InferTokenEnv once at
// start-up and removes it from the environment.
const (
	InferURLEnv         = "GLEANN_DOCS_INFER_URL"
	InferStagesEnv      = "GLEANN_DOCS_INFER_STAGES"
	InferTokenEnv       = "GLEANN_DOCS_INFER_TOKEN"
	InferTokenFileEnv   = "GLEANN_DOCS_INFER_TOKEN_FILE"
	InferAuthHeaderEnv  = "GLEANN_DOCS_INFER_AUTH_HEADER"
	InferAllowPlainEnv  = "GLEANN_DOCS_INFER_ALLOW_PLAINTEXT"
	InferModelLayoutEnv = "GLEANN_DOCS_INFER_MODEL_LAYOUT"
	InferModelDetEnv    = "GLEANN_DOCS_INFER_MODEL_DET"
	InferModelRecEnv    = "GLEANN_DOCS_INFER_MODEL_REC"
	InferBinaryEnv      = "GLEANN_DOCS_INFER_BINARY" // tensors as raw bytes (oip.Options.Binary)
	InferTimeoutEnv     = "GLEANN_DOCS_INFER_TIMEOUT"

	// The Indra engine's stages: model names, the recogniser's character
	// subset and the most lines one reading-order request carries.
	InferModelIndraDetEnv   = "GLEANN_DOCS_INFER_MODEL_INDRA_DET"
	InferModelIndraRecEnv   = "GLEANN_DOCS_INFER_MODEL_INDRA_REC"
	InferModelIndraOrderEnv = "GLEANN_DOCS_INFER_MODEL_INDRA_ORDER"
	InferIndraClassesEnv    = "GLEANN_DOCS_INFER_INDRA_CLASSES"
	InferIndraOrderLinesEnv = "GLEANN_DOCS_INFER_INDRA_ORDER_LINES"
	DefaultIndraOrderLines  = 256

	InferMaxInflightEnv  = "GLEANN_DOCS_INFER_MAX_INFLIGHT"
	InferMaxResponseEnv  = "GLEANN_DOCS_INFER_MAX_RESPONSE_MB"
	DefaultInferStages   = "det,rec,layout"
	DefaultInferTimeout  = 60
	DefaultInferInflight = 4
	DefaultInferMaxMB    = 256
)

// ModelStem is the default remote model name of a stage: the stem of the file
// name of the local model.
func ModelStem(stage string, p OCRProfile) string {
	var file string
	switch stage {
	case StageLayout:
		file = LayoutModel.File
	case StageDet:
		file = p.Det.File
	case StageRec:
		file = p.Rec.File
	case StageIndraDet, StageIndraRec, StageIndraOrder:
		return stage // the local files are det/rec/order.onnx: too generic a name for a server
	}
	return strings.TrimSuffix(file, ".onnx")
}

// ParseStages parses a comma list of stage names ("" = the default, the three
// PP-OCR stages) and returns them in probing order without duplicates. The
// Indra stages (indra_det, indra_rec, indra_order) are never in the default.
func ParseStages(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		s = DefaultInferStages
	}
	want := map[string]bool{}
	for _, f := range strings.Split(s, ",") {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if !slices.Contains(Stages, f) && !slices.Contains(IndraStages, f) {
			return nil, fmt.Errorf("unknown stage %q (use %s)", f, stageUse)
		}
		want[f] = true
	}
	var out []string
	for _, st := range append(slices.Clone(Stages), IndraStages...) {
		if want[st] {
			out = append(out, st)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no stage named (use %s)", stageUse)
	}
	return out, nil
}

const stageUse = "layout, det, rec, indra_det, indra_rec, indra_order"

// SplitStages separates a parsed stage list into the PP-OCR stages and the Indra stages.
func SplitStages(stages []string) (pp, indra []string) {
	for _, s := range stages {
		if slices.Contains(IndraStages, s) {
			indra = append(indra, s)
		} else {
			pp = append(pp, s)
		}
	}
	return pp, indra
}

// InferSettings are the parsed remote inference settings.
type InferSettings struct {
	URL            string
	Token          string // never logged
	AuthHeader     string
	AllowPlaintext bool
	Binary         bool // raw values instead of numbers as text
	Stages         []string
	Models         map[string]string // stage -> model name; "" = default stem
	Timeout        time.Duration
	MaxInflight    int
	MaxResponseMB  int

	// IndraClasses selects the recogniser's character set: "" or "auto" (by the
	// class count the server declares), "full" or "tr-en". IndraOrderLines is
	// the most lines one reading-order request carries (bigger pages are
	// ordered by the local model).
	IndraClasses    string
	IndraOrderLines int

	// Fallback is what a stage does when the server is unavailable: FallbackLocal or FallbackError.
	Fallback string
	// FallbackIdle is how long an idle local fallback model stays loaded (see ParseFallbackIdle; negative = never).
	FallbackIdle time.Duration
}

// InferSettingsFromEnv reads the settings through lookup (os.Getenv). It
// returns nil when no address is set, which means every stage runs locally.
// The token is not read here.
func InferSettingsFromEnv(lookup func(string) string) (*InferSettings, error) {
	url := strings.TrimSpace(lookup(InferURLEnv))
	if url == "" {
		return nil, nil
	}
	s := &InferSettings{URL: url, AuthHeader: strings.TrimSpace(lookup(InferAuthHeaderEnv)), Models: map[string]string{}}
	switch strings.ToLower(lookup(InferAllowPlainEnv)) {
	case "1", "true", "yes", "on":
		s.AllowPlaintext = true
	}
	switch strings.ToLower(strings.TrimSpace(lookup(InferBinaryEnv))) {
	case "1", "true", "yes", "on":
		s.Binary = true
	}
	var err error
	if s.Stages, err = ParseStages(lookup(InferStagesEnv)); err != nil {
		return nil, fmt.Errorf("%s: %w", InferStagesEnv, err)
	}
	for stage, env := range map[string]string{StageLayout: InferModelLayoutEnv, StageDet: InferModelDetEnv, StageRec: InferModelRecEnv,
		StageIndraDet: InferModelIndraDetEnv, StageIndraRec: InferModelIndraRecEnv, StageIndraOrder: InferModelIndraOrderEnv} {
		if v := strings.TrimSpace(lookup(env)); v != "" {
			if _, err := oip.ParseModelRef(v); err != nil {
				return nil, fmt.Errorf("%s: %w", env, err)
			}
			s.Models[stage] = v
		}
	}
	num := func(env string, def, lo, hi int) (int, error) {
		v := strings.TrimSpace(lookup(env))
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			return 0, fmt.Errorf("%s: want a whole number %d..%d", env, lo, hi)
		}
		return n, nil
	}
	if s.Fallback, err = ParseFallback(lookup(InferFallbackEnv)); err != nil {
		// A bad value must not switch the page parser off: pages that need OCR would then be skipped from a
		// successful conversion. It behaves as the default and says so, once.
		s.Fallback = FallbackLocal
		bad := lookup(InferFallbackEnv)
		if _, said := badFallbackSaid.LoadOrStore(bad, true); !said {
			log.Printf("[infer] %s=%q is not valid (%v): using the default, %s", InferFallbackEnv, bad, err, FallbackLocal)
		}
	}
	if s.FallbackIdle, err = ParseFallbackIdle(lookup(InferFallbackIdleEnv)); err != nil {
		bad := lookup(InferFallbackIdleEnv)
		s.FallbackIdle = DefaultFallbackIdle
		if _, said := badFallbackSaid.LoadOrStore("idle:"+bad, true); !said {
			log.Printf("[infer] %s=%q is not valid (%v): using the default, %s", InferFallbackIdleEnv, bad, err, DefaultFallbackIdle)
		}
	}
	secs, err := num(InferTimeoutEnv, DefaultInferTimeout, 1, 900)
	if err != nil {
		return nil, err
	}
	s.Timeout = time.Duration(secs) * time.Second
	if s.MaxInflight, err = num(InferMaxInflightEnv, DefaultInferInflight, 1, 64); err != nil {
		return nil, err
	}
	if s.MaxResponseMB, err = num(InferMaxResponseEnv, DefaultInferMaxMB, 1, 4096); err != nil {
		return nil, err
	}
	if s.IndraOrderLines, err = num(InferIndraOrderLinesEnv, DefaultIndraOrderLines, 2, 100000); err != nil {
		return nil, err
	}
	switch v := strings.ToLower(strings.TrimSpace(lookup(InferIndraClassesEnv))); v {
	case "", "auto":
		s.IndraClasses = "auto"
	case "full", "tr-en":
		s.IndraClasses = v
	default:
		return nil, fmt.Errorf("%s: want auto, full or tr-en", InferIndraClassesEnv)
	}
	return s, nil
}

// ModelName is the model name of a stage on the server: the setting, else the default.
func (s *InferSettings) ModelName(stage string, p OCRProfile) string {
	if n := s.Models[stage]; n != "" {
		return n
	}
	return ModelStem(stage, p)
}

// Client builds the connection to the server from the settings.
func (s *InferSettings) Client() (*oip.Client, error) {
	return oip.New(oip.Options{
		BaseURL: s.URL, Token: s.Token, AuthHeader: s.AuthHeader, AllowPlaintext: s.AllowPlaintext, Binary: s.Binary,
		Timeout: s.Timeout, MaxInflight: s.MaxInflight, MaxResponseBytes: int64(s.MaxResponseMB) << 20,
	})
}

// NewRemote builds the remote stage set of the PP-OCR parser for profile. A
// remote recogniser is refused for a profile whose character list lives inside
// the model. It returns nil, nil when no PP-OCR stage is listed (only Indra stages).
func (s *InferSettings) NewRemote(profile OCRProfile) (*Remote, error) {
	cfg := RemoteConfig{Fallback: s.Fallback, FallbackIdle: s.FallbackIdle}
	pp, _ := SplitStages(s.Stages)
	if len(pp) == 0 {
		return nil, nil
	}
	for _, st := range pp {
		name := s.Models[st]
		if name == "" {
			name = ModelStem(st, profile)
		}
		switch st {
		case StageLayout:
			cfg.Layout = name
		case StageDet:
			cfg.Det = name
		case StageRec:
			if profile.Dict == nil {
				return nil, fmt.Errorf("the %s profile cannot use a remote recogniser: its character list is inside the model", profile.Name)
			}
			cfg.Rec = name
		}
	}
	c, err := s.Client()
	if err != nil {
		return nil, err
	}
	cfg.Client = c
	return NewRemote(cfg)
}

// StageModels lists the model files a profile needs locally given the remote
// stages: the files of every stage that runs on this machine, plus the
// character list (a remote recogniser still needs it). With nothing remote it
// is DefaultModels.
func StageModels(p OCRProfile, r *Remote) []ModelSpec {
	var remote []string
	for _, st := range Stages {
		if r.has(st) {
			remote = append(remote, st)
		}
	}
	return StageModelsFor(p, remote)
}

// StageModelsFor is StageModels for a list of remote stage names, for callers
// (setup screens, `models`) that have the settings but no connected Remote.
func StageModelsFor(p OCRProfile, remote []string) []ModelSpec {
	has := func(stage string) bool {
		for _, s := range remote {
			if s == stage {
				return true
			}
		}
		return false
	}
	var specs []ModelSpec
	if !has(StageLayout) {
		specs = append(specs, LayoutModel)
	}
	if !has(StageDet) {
		specs = append(specs, p.Det)
	}
	if !has(StageRec) {
		specs = append(specs, p.Rec)
	}
	if p.Dict != nil {
		specs = append(specs, *p.Dict)
	}
	return specs
}

// NeedsONNXRuntime reports whether any stage runs on a local session.
func NeedsONNXRuntime(r *Remote) bool { return !r.AllRemote() }

// NeedsONNXRuntimeFor is NeedsONNXRuntime for a list of remote stage names.
func NeedsONNXRuntimeFor(remote []string) bool { return len(remote) < len(Stages) }

// RemoteStagesFromEnv names the stages that run on a remote server according
// to the settings read through lookup; nil when no address is set or the
// stage list is invalid (the engine then does not start remote inference).
func RemoteStagesFromEnv(lookup func(string) string) []string {
	if strings.TrimSpace(lookup(InferURLEnv)) == "" {
		return nil
	}
	stages, err := ParseStages(lookup(InferStagesEnv))
	if err != nil {
		return nil
	}
	pp, _ := SplitStages(stages)
	return pp
}

// IndraStagesFromEnv names the Indra stages that run on a remote server
// according to the settings read through lookup; nil when no address is set,
// the list is invalid or names none.
func IndraStagesFromEnv(lookup func(string) string) []string {
	if strings.TrimSpace(lookup(InferURLEnv)) == "" {
		return nil
	}
	stages, err := ParseStages(lookup(InferStagesEnv))
	if err != nil {
		return nil
	}
	_, ind := SplitStages(stages)
	return ind
}

// badFallbackSaid holds the invalid infer_fallback values already reported, so that a value that settings are read
// with more than once is reported once.
var badFallbackSaid sync.Map

// resetBadSettingWarnings forgets the invalid values already reported (for tests that check the warning).
func resetBadSettingWarnings() { badFallbackSaid.Clear() }
