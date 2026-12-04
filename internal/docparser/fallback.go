package docparser

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// What a remote stage does when the inference server is unavailable (it is down,
// unreachable, not ready, refuses the key or no longer serves the model, after
// the client's own retries).
//
//	local  run that stage on the local ONNX model, when its weights and ONNX
//	       Runtime are already installed (nothing is ever downloaded: devices may
//	       be offline); otherwise fail with a 503 that names the missing file
//	error  fail the conversion with a 503
//
// A malformed answer (oip.ErrBadResponse) and a refusal of one call are not an
// outage: they keep their per-item handling in both modes.
const (
	InferFallbackEnv = "GLEANN_DOCS_INFER_FALLBACK"
	FallbackLocal    = "local"
	FallbackError    = "error"
)

// ParseFallback parses the setting ("" = local).
func ParseFallback(s string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case "", FallbackLocal:
		return FallbackLocal, nil
	case FallbackError:
		return FallbackError, nil
	}
	return "", fmt.Errorf("want %s or %s", FallbackLocal, FallbackError)
}

// Fallback is the mode of the remote stage set ("local" or "error"). A Remote built without a mode (RemoteConfig
// left empty) fails an outage as before; the settings default to local (see ParseFallback).
func (r *Remote) Fallback() string {
	if r == nil || r.fallback == "" {
		return FallbackError
	}
	return r.fallback
}

// UsesLocalFallback reports whether an error means a remote stage should run on
// the local model instead: an outage while the mode is local and the caller is
// still waiting.
func (r *Remote) UsesLocalFallback(ctx context.Context, err error) bool {
	return r != nil && r.Fallback() == FallbackLocal && ctx.Err() == nil && errors.Is(err, oip.ErrInferUnavailable)
}

// FallbackFailed is the error of an outage whose local fallback cannot run: it
// names the stage, why the local model is unusable (the missing file) and the
// remote error, and stays an oip.ErrInferUnavailable so that the conversion
// fails with a 503 and Retry-After.
func FallbackFailed(stage string, remoteErr, localErr error) error {
	return fmt.Errorf("%s: the local fallback is not available (%w); the remote stage failed: %w", stage, localErr, remoteErr)
}

// FallbackRunFailed is the error of a local fallback that opened but failed to
// run (a runtime error, out of memory, a model of another version). The local
// model replaces an unavailable server, so this is that stage failing: it stays
// an oip.ErrInferUnavailable (503), never a page to skip.
func FallbackRunFailed(stage string, remoteErr, runErr error) error {
	return fmt.Errorf("%s: the local fallback failed to run (%w); the remote stage failed: %w", stage, runErr, remoteErr)
}

// FallbackNotes holds what one conversion has already said, so that an outage
// is logged once per conversion and not once per page.
type FallbackNotes struct {
	mu   sync.Mutex
	said bool
}

type notesKey struct{}

// WithFallbackNotes returns a context that carries the notes of one conversion.
func WithFallbackNotes(ctx context.Context) context.Context {
	if _, ok := ctx.Value(notesKey{}).(*FallbackNotes); ok {
		return ctx
	}
	return context.WithValue(ctx, notesKey{}, &FallbackNotes{})
}

// NoteFallback logs, the first time in a conversion, that a stage runs on the
// local model because the server is unavailable. Without notes in ctx (a parser
// used outside the engine) it logs every time.
func NoteFallback(ctx context.Context, stage string, remoteErr error) {
	if n, ok := ctx.Value(notesKey{}).(*FallbackNotes); ok {
		n.mu.Lock()
		said := n.said
		n.said = true
		n.mu.Unlock()
		if said {
			return
		}
	}
	log.Printf("[infer] remote %s is unavailable (%s): the stages that fail run on the local models for this conversion (infer_fallback=local)",
		stage, oip.Detail(remoteErr))
}

// lazyRunner opens a local runner the first time an outage needs it. A failed
// open is not remembered: weights installed afterwards (models download) are
// picked up by the next page without a restart.
type lazyRunner[T interface{ Close() error }] struct {
	open func() (T, error)

	mu sync.Mutex
	v  T
	ok bool
}

func (l *lazyRunner[T]) get() (T, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ok {
		return l.v, nil
	}
	v, err := l.open()
	if err != nil {
		var zero T
		return zero, err
	}
	l.v, l.ok = v, true
	return v, nil
}

func (l *lazyRunner[T]) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ok {
		return nil
	}
	l.ok = false
	return l.v.Close()
}

// onOutage returns the local runner for a failed remote call, or the error to
// give instead.
func onOutage[T interface{ Close() error }](ctx context.Context, r *Remote, l *lazyRunner[T], stage string, err error) (T, error) {
	var zero T
	if !r.UsesLocalFallback(ctx, err) {
		return zero, err
	}
	loc, lerr := l.get()
	if lerr != nil {
		return zero, FallbackFailed(stage, err, lerr)
	}
	NoteFallback(ctx, stage, err)
	return loc, nil
}

// fbLayout, fbDet and fbRec run a stage on the server and, in an outage, on the
// local model. The local model is opened on the first outage only.
type fbLayout struct {
	remote layoutRunner
	r      *Remote
	local  lazyRunner[layoutRunner]
}

func (f *fbLayout) Run(ctx context.Context, chw []float32) (scores, regs [4][]float32, err error) {
	scores, regs, err = f.remote.Run(ctx, chw)
	if err == nil {
		return scores, regs, nil
	}
	remoteErr := err
	loc, err := onOutage(ctx, f.r, &f.local, "layout", remoteErr)
	if err != nil {
		return scores, regs, err
	}
	scores, regs, err = loc.Run(ctx, chw)
	if err != nil {
		return scores, regs, FallbackRunFailed("layout", remoteErr, err)
	}
	return scores, regs, nil
}

func (f *fbLayout) Close() error { return f.local.close() }

type fbDet struct {
	remote detRunner
	r      *Remote
	local  lazyRunner[detRunner]
}

func (f *fbDet) Run(ctx context.Context, data []float32, h, w int) ([]float32, int, int, error) {
	p, oh, ow, err := f.remote.Run(ctx, data, h, w)
	if err == nil {
		return p, oh, ow, nil
	}
	remoteErr := err
	loc, err := onOutage(ctx, f.r, &f.local, "text detection", remoteErr)
	if err != nil {
		return nil, 0, 0, err
	}
	p, oh, ow, err = loc.Run(ctx, data, h, w)
	if err != nil {
		return nil, 0, 0, FallbackRunFailed("text detection", remoteErr, err)
	}
	return p, oh, ow, nil
}

func (f *fbDet) Close() error { return f.local.close() }

type fbRec struct {
	remote recRunner
	r      *Remote
	local  lazyRunner[recRunner]
}

func (f *fbRec) Run(ctx context.Context, data []float32, n, w int) ([]float32, int, int, error) {
	p, steps, classes, err := f.remote.Run(ctx, data, n, w)
	if err == nil {
		return p, steps, classes, nil
	}
	remoteErr := err
	loc, err := onOutage(ctx, f.r, &f.local, "text recognition", remoteErr)
	if err != nil {
		return nil, 0, 0, err
	}
	p, steps, classes, err = loc.Run(ctx, data, n, w)
	if err != nil {
		return nil, 0, 0, FallbackRunFailed("text recognition", remoteErr, err)
	}
	return p, steps, classes, nil
}

func (f *fbRec) Close() error { return f.local.close() }

// FallbackSpecs lists the local model files the remote stages would need in an
// outage: those StageModelsFor leaves out. The character list is not among
// them (a remote recogniser already needs it).
func FallbackSpecs(p OCRProfile, remote []string) []ModelSpec {
	var specs []ModelSpec
	for _, st := range remote {
		switch st {
		case StageLayout:
			specs = append(specs, LayoutModel)
		case StageDet:
			specs = append(specs, p.Det)
		case StageRec:
			specs = append(specs, p.Rec)
		}
	}
	return specs
}

// FallbackMissing returns what the local fallback lacks: the files of specs that
// are not in dir and, when needORT, ONNX Runtime. It only stats files (the
// models are not checksummed: an image may ship its own weights, and a
// download only renames a verified file into place) and never downloads; an
// empty result means the fallback can start. dir "" is ModelDir().
func FallbackMissing(dir string, specs []ModelSpec, needORT bool) []string {
	if dir == "" {
		dir = ModelDir()
	}
	var missing []string
	for _, s := range specs {
		if _, ok := embeddedModel(s.File); ok {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, s.File)); err != nil {
			missing = append(missing, s.File)
		}
	}
	if needORT {
		if _, err := FindORTLibrary(); err != nil {
			missing = append(missing, "onnxruntime")
		}
	}
	return missing
}

// FallbackMissingError is nil when FallbackMissing finds nothing missing, else an error that names each file with
// its path and the ONNX Runtime problem, for the message of an outage that cannot fall back. It wraps
// ErrModelMissing when a model file is absent. install is the command that fetches the files.
func FallbackMissingError(dir string, specs []ModelSpec, needORT bool, install string) error {
	if dir == "" {
		dir = ModelDir()
	}
	var parts []string
	var files bool
	for _, name := range FallbackMissing(dir, specs, false) {
		parts = append(parts, filepath.Join(dir, name))
		files = true
	}
	if needORT {
		if _, err := FindORTLibrary(); err != nil {
			parts = append(parts, err.Error())
		}
	}
	if len(parts) == 0 {
		return nil
	}
	msg := "missing: " + strings.Join(parts, "; ") + " (nothing is downloaded at run time; `" + install + "` installs the files)"
	if files {
		return fmt.Errorf("%w: %s", ErrModelMissing, msg)
	}
	return errors.New(msg)
}

// FallbackStatus is what /health and the setup screens report about the local
// fallback.
type FallbackStatus struct {
	Mode    string   // "local" or "error"
	Ready   bool     // Mode is local and nothing is missing
	Missing []string // file names (and "onnxruntime") that are not installed
}

// Fallback reports the mode and whether the local models are installed for the
// stages that run on the server.
func (p *Parser) Fallback() FallbackStatus {
	r := p.Remote()
	if r == nil {
		return FallbackStatus{}
	}
	st := FallbackStatus{Mode: r.Fallback()}
	if st.Mode != FallbackLocal {
		return st
	}
	prof, err := ProfileByName(p.opts.Profile)
	if err != nil {
		return st
	}
	var remote []string
	for _, s := range Stages {
		if r.has(s) {
			remote = append(remote, s)
		}
	}
	st.Missing = FallbackMissing(p.opts.ModelDir, FallbackSpecs(prof, remote), true)
	st.Ready = len(st.Missing) == 0
	return st
}
