package docparser

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// Environment variables of the remote inference settings. The settings file
// and the settings API set the same values (see internal/config); a variable
// that is set wins over the file. The token has no variable that config.Apply
// exports (children would inherit it): the engine reads InferTokenEnv once at
// start-up and removes it from the environment.
const (
	InferURLEnv          = "GLEANN_DOCS_INFER_URL"
	InferStagesEnv       = "GLEANN_DOCS_INFER_STAGES"
	InferTokenEnv        = "GLEANN_DOCS_INFER_TOKEN"
	InferTokenFileEnv    = "GLEANN_DOCS_INFER_TOKEN_FILE"
	InferAuthHeaderEnv   = "GLEANN_DOCS_INFER_AUTH_HEADER"
	InferAllowPlainEnv   = "GLEANN_DOCS_INFER_ALLOW_PLAINTEXT"
	InferModelLayoutEnv  = "GLEANN_DOCS_INFER_MODEL_LAYOUT"
	InferModelDetEnv     = "GLEANN_DOCS_INFER_MODEL_DET"
	InferModelRecEnv     = "GLEANN_DOCS_INFER_MODEL_REC"
	InferTimeoutEnv      = "GLEANN_DOCS_INFER_TIMEOUT"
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
	}
	return strings.TrimSuffix(file, ".onnx")
}

// ParseStages parses a comma list of stage names ("" = the default, all three)
// and returns them in probing order without duplicates.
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
		known := false
		for _, st := range Stages {
			known = known || st == f
		}
		if !known {
			return nil, fmt.Errorf("unknown stage %q (use layout, det, rec)", f)
		}
		want[f] = true
	}
	var out []string
	for _, st := range Stages {
		if want[st] {
			out = append(out, st)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no stage named (use layout, det, rec)")
	}
	return out, nil
}

// InferSettings are the parsed remote inference settings.
type InferSettings struct {
	URL            string
	Token          string // never logged
	AuthHeader     string
	AllowPlaintext bool
	Stages         []string
	Models         map[string]string // stage -> model name; "" = default stem
	Timeout        time.Duration
	MaxInflight    int
	MaxResponseMB  int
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
	var err error
	if s.Stages, err = ParseStages(lookup(InferStagesEnv)); err != nil {
		return nil, fmt.Errorf("%s: %w", InferStagesEnv, err)
	}
	for stage, env := range map[string]string{StageLayout: InferModelLayoutEnv, StageDet: InferModelDetEnv, StageRec: InferModelRecEnv} {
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
	return s, nil
}

// NewRemote builds the remote stage set for profile. A remote recogniser is
// refused for a profile whose character list lives inside the model.
func (s *InferSettings) NewRemote(profile OCRProfile) (*Remote, error) {
	cfg := RemoteConfig{}
	for _, st := range s.Stages {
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
	c, err := oip.New(oip.Options{
		BaseURL: s.URL, Token: s.Token, AuthHeader: s.AuthHeader, AllowPlaintext: s.AllowPlaintext,
		Timeout: s.Timeout, MaxInflight: s.MaxInflight, MaxResponseBytes: int64(s.MaxResponseMB) << 20,
	})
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
	return stages
}
