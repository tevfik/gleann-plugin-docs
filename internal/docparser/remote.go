package docparser

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// The stages that can run on a remote inference server.
const (
	StageLayout = "layout"
	StageDet    = "det"
	StageRec    = "rec"
)

// Stages lists them in the order they are probed.
var Stages = []string{StageLayout, StageDet, StageRec}

// The stages of the Indra engine that can run remotely (see internal/indra).
// They are a separate set: a parser runs either the PP-OCR stages or these.
const (
	StageIndraDet   = "indra_det"
	StageIndraRec   = "indra_rec"
	StageIndraOrder = "indra_order"
)

// IndraStages lists them in the order they are probed.
var IndraStages = []string{StageIndraDet, StageIndraRec, StageIndraOrder}

// StageNames are the tensor names a stage uses on the server: the input and the
// outputs to request, in the order the stage's runner reads them.
type StageNames struct {
	In   string
	Outs []string
}

// StageValidator checks a stage's model metadata against what its runner sends
// and expects, and returns the tensor names to use. A stage that is not
// one of the PP-OCR stages brings its own (the Indra engine's).
type StageValidator func(ref oip.ModelRef, md *oip.Metadata) (StageNames, error)

// ErrInferUnavailable marks a failure of the remote server that every later
// page would hit as well; the engine stops the conversion with it.
var ErrInferUnavailable = oip.ErrInferUnavailable

const (
	probeTimeout    = 5 * time.Second
	minReprobe      = 5 * time.Second
	reprobeInterval = 30 * time.Second
)

// RemoteConfig names the models that run remotely. A stage with an empty model
// stays on the local ONNX Runtime.
type RemoteConfig struct {
	Client           *oip.Client
	Layout, Det, Rec string // "name" or "name@version"
	// Fallback is what a stage does in an outage: FallbackLocal or FallbackError (empty = FallbackError; the
	// settings pass FallbackLocal by default, see ParseFallback).
	Fallback string
	// FallbackIdle unloads an idle local fallback model after this long (0 = DefaultFallbackIdle, negative = never).
	FallbackIdle time.Duration

	// The Indra stages, with the validators that check them (one per named stage).
	IndraDet, IndraRec, IndraOrder string
	Validators                     map[string]StageValidator

	// Test hooks.
	Tick    <-chan time.Time // background probe trigger (default: every 30 s)
	Now     func() time.Time
	OnProbe func(error)
}

// Remote is the set of remote stages of one parser: their model names, the
// tensor names found by the last probe, and whether the server is usable. It
// keeps the answer to "is the server ready" so that a page that needs a stage
// fails at once, without a request, while the server is down.
type Remote struct {
	client       *oip.Client
	refs         map[string]oip.ModelRef
	fallback     string
	fallbackIdle time.Duration
	tick         <-chan time.Time
	now          func() time.Time
	onProbe      func(error)

	pm chan struct{} // one probe at a time (a token held while probing)

	nmu         sync.Mutex
	rechecked   map[string]time.Time // stage -> when a recheck last found the model fine
	flights     map[string]*recheckFlight
	stageHealth map[string]string // stage -> outage kind its last call met, for /health; a passed probe clears what it can see
	stageKinds  map[string]string // stage -> kind of the outage it runs locally for, "" while remote (see NoteStage)

	mu         sync.Mutex
	ready      bool
	kind       string // category of the last failure, "" while ready
	detail     string // operator-facing text of the last failure
	checked    time.Time
	probed     bool
	names      map[string]StageNames
	validators map[string]StageValidator
	recClasses int

	done     chan struct{}
	stopOnce sync.Once
	started  bool
}

// NewRemote validates the model names. It does not contact the server.
func NewRemote(cfg RemoteConfig) (*Remote, error) {
	if cfg.Client == nil {
		return nil, errors.New("a remote stage needs a client")
	}
	r := &Remote{
		client: cfg.Client, refs: map[string]oip.ModelRef{}, names: map[string]StageNames{}, validators: cfg.Validators, fallback: cfg.Fallback, fallbackIdle: cfg.FallbackIdle,
		tick: cfg.Tick, now: cfg.Now, onProbe: cfg.OnProbe, done: make(chan struct{}), pm: make(chan struct{}, 1),
	}
	if r.now == nil {
		r.now = time.Now
	}
	for stage, name := range map[string]string{StageLayout: cfg.Layout, StageDet: cfg.Det, StageRec: cfg.Rec,
		StageIndraDet: cfg.IndraDet, StageIndraRec: cfg.IndraRec, StageIndraOrder: cfg.IndraOrder} {
		if name == "" {
			continue
		}
		if slices.Contains(IndraStages, stage) && cfg.Validators[stage] == nil {
			return nil, fmt.Errorf("%s stage: no validator", stage)
		}
		ref, err := oip.ParseModelRef(name)
		if err != nil {
			return nil, fmt.Errorf("%s stage: %w", stage, err)
		}
		r.refs[stage] = ref
	}
	if len(r.refs) == 0 {
		return nil, errors.New("no stage runs remotely")
	}
	return r, nil
}

// has reports whether the stage runs remotely. It is safe on a nil Remote.
func (r *Remote) has(stage string) bool {
	if r == nil {
		return false
	}
	_, ok := r.refs[stage]
	return ok
}

// Has is the exported form of has.
func (r *Remote) Has(stage string) bool { return r.has(stage) }

// AllRemote reports whether no PP-OCR stage needs a local model or ONNX Runtime.
func (r *Remote) AllRemote() bool {
	if r == nil {
		return false
	}
	for _, st := range Stages {
		if !r.has(st) {
			return false
		}
	}
	return true
}

// HasIndra reports whether the remote stage set serves the Indra engine.
func (r *Remote) HasIndra() bool {
	for _, st := range IndraStages {
		if r.has(st) {
			return true
		}
	}
	return false
}

// Model returns the model name of a remote stage.
func (r *Remote) Model(stage string) string {
	if r == nil {
		return ""
	}
	return r.refs[stage].String()
}

// Host is host:port of the server.
func (r *Remote) Host() string { return r.client.Host() }

// Wire names the form tensors are sent in: "json" or "binary".
func (r *Remote) Wire() string {
	if r.client.Binary() {
		return "binary"
	}
	return "json"
}

// BinaryRefused reports that binary tensors are configured but the server
// refuses them, so that JSON is in use.
func (r *Remote) BinaryRefused() bool { return r.client.BinaryRefused() }

func (r *Remote) workers() int { return r.client.MaxInflight() }

func (r *Remote) setRecClasses(n int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.recClasses = n
	r.mu.Unlock()
}

// Close stops the background probe and drops idle connections.
func (r *Remote) Close() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() { close(r.done) })
	r.client.Close()
}

// Start begins the background probe that retries every 30 s while the server
// is not ready. It returns at once; Close stops it.
func (r *Remote) Start() {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.mu.Unlock()
	tick := r.tick
	var stop func() bool
	if tick == nil {
		t := time.NewTicker(reprobeInterval)
		tick, stop = t.C, func() bool { t.Stop(); return true }
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer cancel()
		if stop != nil {
			defer stop()
		}
		for {
			select {
			case <-r.done:
				return
			case <-tick:
				r.mu.Lock()
				ready := r.ready
				r.mu.Unlock()
				if !ready {
					_ = r.Probe(ctx)
				}
			}
		}
	}()
	go func() { // a probe in flight ends with Close
		<-r.done
		cancel()
	}()
}

// Probe checks the server and every remote stage's model against what the
// plugin sends and expects, and records the result. The whole probe is bounded
// by 5 s.
func (r *Remote) Probe(ctx context.Context) error {
	return r.probeSince(ctx, time.Time{})
}

// probeSince probes unless another probe finished after since while this one
// waited its turn: then that result stands, so a burst of callers on a dead
// server costs one probe, not one each. A caller that stops waiting gets its
// own context error.
func (r *Remote) probeSince(ctx context.Context, since time.Time) error {
	select {
	case r.pm <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.pm }()
	if !since.IsZero() {
		r.mu.Lock()
		ready, probed, checked, kind, detail := r.ready, r.probed, r.checked, r.kind, r.detail
		r.mu.Unlock()
		if probed && checked.After(since) {
			if ready {
				return nil
			}
			return oip.Unavailable(kind, "%s", detail)
		}
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	names, err := r.probe(ctx)
	if err != nil {
		if perr := parent.Err(); perr != nil {
			return perr // the caller went away: nothing was learnt about the server
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = oip.Unavailable("timeout", "the probe took longer than %s", probeTimeout)
		}
	}
	r.mu.Lock()
	r.probed = true
	r.checked = r.now()
	if err != nil {
		r.ready, r.kind, r.detail = false, kindOf(err), clean(oip.Detail(err), 400)
	} else {
		r.ready, r.kind, r.detail, r.names = true, "", "", names
	}
	r.mu.Unlock()
	if err == nil {
		r.clearProbeVisible()
	}
	if r.onProbe != nil {
		r.onProbe(err)
	}
	return err
}

// clearProbeVisible drops, from what /health reports per stage, the outages a passing probe rules out: an
// unreachable, refusing, redirecting or mismatched server, or a missing model. A refusal of the inference call itself
// (not_ready: 429, 502, 503, 504) stays, because a ready check that passes cannot rule it out; a call of the stage
// that succeeds clears it.
func (r *Remote) clearProbeVisible() {
	r.nmu.Lock()
	defer r.nmu.Unlock()
	for stage, kind := range r.stageHealth {
		if kind != "not_ready" {
			delete(r.stageHealth, stage)
		}
	}
}

func kindOf(err error) string {
	if k := oip.Kind(err); k != "" {
		return k
	}
	return "not ready"
}

func (r *Remote) probe(ctx context.Context) (map[string]StageNames, error) {
	if err := r.client.Ready(ctx); err != nil {
		return nil, err
	}
	r.mu.Lock()
	classes := r.recClasses
	r.mu.Unlock()
	names := map[string]StageNames{}
	for _, stage := range append(slices.Clone(Stages), IndraStages...) {
		ref, ok := r.refs[stage]
		if !ok {
			continue
		}
		if err := r.client.ModelReady(ctx, ref); err != nil {
			return nil, err
		}
		md, err := r.client.ModelMetadata(ctx, ref)
		if err != nil {
			return nil, err
		}
		var sn StageNames
		if v := r.validators[stage]; v != nil {
			sn, err = v(ref, md)
		} else {
			var in, out string
			in, out, err = validateStage(stage, ref, md, classes)
			sn = StageNames{In: in}
			if out != "" {
				sn.Outs = []string{out}
			}
		}
		if err != nil {
			return nil, oip.Unavailable("model mismatch", "%v", err)
		}
		names[stage] = sn
	}
	return names, nil
}

// gate returns nil when the server is usable. When it is not, it probes again
// if the last check is at least 5 s old, so a server that came back is used at
// the next page, and otherwise fails at once.
func (r *Remote) gate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	ready, last, kind, detail, probed := r.ready, r.checked, r.kind, r.detail, r.probed
	r.mu.Unlock()
	if ready {
		return nil
	}
	conv := convOf(ctx)
	if conv == nil || !conv.down.Load() {
		first := conv != nil && conv.probed.CompareAndSwap(false, true)
		if !probed || first || r.now().Sub(last) >= minReprobe {
			if !probed {
				last = time.Unix(0, 1) // any finished probe is newer
			}
			if err := r.probeSince(ctx, last); err == nil {
				return nil
			} else if perr := ctx.Err(); perr != nil {
				return perr
			}
			r.mu.Lock()
			kind, detail = r.kind, r.detail
			r.mu.Unlock()
			if conv != nil {
				conv.down.Store(true)
			}
		}
	}
	if kind == "" {
		kind, detail = "not ready", "the remote inference server has not been probed yet"
	}
	return oip.Unavailable(kind, "%s", detail)
}

// markDown records that a call found the server unusable; the next calls fail
// fast until a probe succeeds.
func (r *Remote) markDown(err error) {
	r.mu.Lock()
	r.ready, r.kind, r.detail = false, kindOf(err), clean(oip.Detail(err), 400)
	r.checked = r.now()
	r.mu.Unlock()
}

// infer runs one call of a stage through the gate. A failure that means the
// server is unusable opens the circuit; a failure of one call does not.
func (r *Remote) infer(ctx context.Context, stage string, in func(inName string) []oip.Tensor, outputs func(outName string) []oip.OutputSpec) ([]oip.Tensor, error) {
	return r.Infer(ctx, stage,
		func(n StageNames) []oip.Tensor { return in(n.In) },
		func(n StageNames) []oip.OutputSpec {
			out := ""
			if len(n.Outs) > 0 {
				out = n.Outs[0]
			}
			return outputs(out)
		})
}

// Infer runs one call of a stage through the gate, with the tensor names the
// last probe found. A failure that means the server is unusable opens the
// circuit (and is an oip.ErrInferUnavailable); a failure of one call does not.
func (r *Remote) Infer(ctx context.Context, stage string, in func(StageNames) []oip.Tensor, outputs func(StageNames) []oip.OutputSpec) ([]oip.Tensor, error) {
	res, err := r.inferStage(ctx, stage, in, outputs)
	r.noteHealth(stage, err)
	return res, err
}

// noteHealth keeps, for /health, what the last call of the stage met: the kind of an outage, which stays until a call
// of the stage succeeds (or a probe rules it out, see clearProbeVisible). This covers a stage that runs no local
// fallback too, where an overloaded server would otherwise read ok after a passed probe while every call fails.
func (r *Remote) noteHealth(stage string, err error) {
	if err != nil && !errors.Is(err, oip.ErrInferUnavailable) {
		return // not an outage: a page problem says nothing about the server
	}
	r.nmu.Lock()
	defer r.nmu.Unlock()
	if err == nil {
		delete(r.stageHealth, stage)
		return
	}
	if r.stageHealth == nil {
		r.stageHealth = map[string]string{}
	}
	r.stageHealth[stage] = KindName(oip.Kind(err))
}

func (r *Remote) inferStage(ctx context.Context, stage string, in func(StageNames) []oip.Tensor, outputs func(StageNames) []oip.OutputSpec) ([]oip.Tensor, error) {
	if err := r.gate(ctx); err != nil {
		return nil, err
	}
	r.mu.Lock()
	names := r.names[stage]
	r.mu.Unlock()
	started := r.now()
	res, err := r.client.Infer(ctx, r.refs[stage], in(names), outputs(names))
	if err != nil && errors.Is(err, oip.ErrInferUnavailable) {
		r.markDown(err)
	} else if err != nil {
		if rerr := r.Recheck(ctx, stage, started, err); rerr != nil {
			return nil, rerr
		}
	}
	return res, err
}

// RemoteStatus is what /health reports. It never holds the address, the key or
// text from the server.
type RemoteStatus struct {
	Ready      bool
	Probed     bool
	Reason     string // category of the failure, "" while ready
	Stages     map[string]string
	CheckedAgo time.Duration
}

// Status returns the cached state; it never contacts the server.
func (r *Remote) Status() RemoteStatus {
	st := RemoteStatus{Stages: map[string]string{}}
	if r == nil {
		return st
	}
	list := Stages
	if r.HasIndra() {
		list = IndraStages
	}
	for _, s := range list {
		st.Stages[s] = "local"
		if r.has(s) {
			st.Stages[s] = "remote"
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st.Ready, st.Probed, st.Reason = r.ready, r.probed, r.kind
	if r.probed {
		st.CheckedAgo = r.now().Sub(r.checked)
	} else {
		st.Reason = "not probed yet"
	}
	return st
}

// Detail is the operator-facing text of the last failure ("" while ready),
// for logs and the settings screen. It holds no key; it may name the model.
func (r *Remote) Detail() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.detail
}

// clean makes server-derived text safe to print: one line, no control
// characters, at most n bytes.
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

func shapeText(s []int64) string {
	parts := make([]string, len(s))
	for i, d := range s {
		parts[i] = fmt.Sprint(d)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// dimOK reports whether a declared dimension fits: -1 means variable and fits anything.
func dimOK(got, want int64) bool { return got == -1 || got == want }

// batchOK accepts a variable or a unit batch dimension.
func batchOK(got int64) bool { return got == -1 || got == 1 }

// validateStage checks the model's declared tensors against what the plugin
// sends and expects, and returns the input and output tensor names to use.
// Every message names the stage's model, the tensor, what the server declares
// and what is needed.
func validateStage(stage string, ref oip.ModelRef, md *oip.Metadata, recClasses int) (inName, outName string, err error) {
	model := fmt.Sprintf("remote model %q", clean(ref.String(), 128))
	tensor := func(kind string, t oip.TensorMeta) string {
		return fmt.Sprintf("%s: %s %q", model, kind, clean(t.Name, 128))
	}
	fp32 := func(kind string, t oip.TensorMeta) error {
		if t.Datatype != "FP32" {
			return fmt.Errorf("%s has datatype %s, the plugin needs FP32", tensor(kind, t), clean(t.Datatype, 16))
		}
		return nil
	}
	mismatch := func(kind string, t oip.TensorMeta, want string) error {
		return fmt.Errorf("%s is %s, expected %s", tensor(kind, t), shapeText(t.Shape), want)
	}

	if stage == StageLayout {
		if len(md.Inputs) != 1 || md.Inputs[0].Name != "image" {
			return "", "", fmt.Errorf("%s: expected one input named \"image\"", model)
		}
		in := md.Inputs[0]
		if err := fp32("input", in); err != nil {
			return "", "", err
		}
		if len(in.Shape) != 4 || !batchOK(in.Shape[0]) || in.Shape[1] != 3 || !dimOK(in.Shape[2], layoutInH) || !dimOK(in.Shape[3], layoutInW) {
			return "", "", mismatch("input", in, fmt.Sprintf("[1,3,%d,%d]", layoutInH, layoutInW))
		}
		have := map[string]oip.TensorMeta{}
		for _, o := range md.Outputs {
			have[o.Name] = o
		}
		for i, name := range layoutOutputs {
			o, ok := have[name]
			if !ok {
				return "", "", fmt.Errorf("%s: output %q is missing; the plugin needs %s", model, name, strings.Join(layoutOutputs, ", "))
			}
			if err := fp32("output", o); err != nil {
				return "", "", err
			}
			cells, width := int64(layoutCells(i%4)), int64(layoutClsN)
			if i >= 4 {
				width = 4 * layoutBins
			}
			if len(o.Shape) != 3 || !batchOK(o.Shape[0]) || !dimOK(o.Shape[1], cells) || o.Shape[2] != width {
				return "", "", mismatch("output", o, fmt.Sprintf("[1,%d,%d]", cells, width))
			}
		}
		return "image", "", nil
	}

	if len(md.Inputs) != 1 || len(md.Outputs) != 1 {
		return "", "", fmt.Errorf("%s has %d inputs and %d outputs; the plugin needs a model with one of each", model, len(md.Inputs), len(md.Outputs))
	}
	in, out := md.Inputs[0], md.Outputs[0]
	if err := fp32("input", in); err != nil {
		return "", "", err
	}
	if err := fp32("output", out); err != nil {
		return "", "", err
	}
	fixed := func(what string) error {
		return fmt.Errorf("%s: input %q is %s; this plugin sends variable %s, and fixed-shape models are not supported yet",
			model, clean(in.Name, 128), shapeText(in.Shape), what)
	}
	switch stage {
	case StageDet:
		if len(in.Shape) != 4 || !batchOK(in.Shape[0]) || in.Shape[1] != 3 {
			return "", "", mismatch("input", in, "[1,3,-1,-1]")
		}
		if in.Shape[2] >= 0 || in.Shape[3] >= 0 {
			return "", "", fixed("image sizes")
		}
		if len(out.Shape) != 4 || !batchOK(out.Shape[0]) || !dimOK(out.Shape[1], 1) {
			return "", "", mismatch("output", out, "[1,1,-1,-1]")
		}
	case StageRec:
		if len(in.Shape) != 4 || !batchOK(in.Shape[0]) || in.Shape[1] != 3 || !dimOK(in.Shape[2], recHeight) {
			return "", "", mismatch("input", in, fmt.Sprintf("[1,3,%d,-1]", recHeight))
		}
		if in.Shape[3] >= 0 {
			return "", "", fixed("line widths")
		}
		if len(out.Shape) != 3 || !batchOK(out.Shape[0]) {
			return "", "", mismatch("output", out, fmt.Sprintf("[1,-1,%d]", recClasses))
		}
		if recClasses > 0 && !dimOK(out.Shape[2], int64(recClasses)) {
			return "", "", fmt.Errorf("%s: output %q is %s, the character list needs %d classes",
				model, clean(out.Name, 128), shapeText(out.Shape), recClasses)
		}
	}
	return clean(in.Name, 128), clean(out.Name, 128), nil
}

// layoutCells is the number of grid cells of feature level lvl.
func layoutCells(lvl int) int {
	s := layoutStrides[lvl]
	return ((layoutInH + s - 1) / s) * ((layoutInW + s - 1) / s)
}

// --- runners -------------------------------------------------------------

type remoteLayout struct{ r *Remote }

func (l *remoteLayout) Close() error { return nil } // the Parser closes the Remote

func (l *remoteLayout) Run(ctx context.Context, chw []float32) (scores, regs [4][]float32, err error) {
	started := l.r.now()
	defer func() { err = l.r.recheckedErr(ctx, StageLayout, started, err) }()
	res, err := l.r.infer(ctx, StageLayout,
		func(string) []oip.Tensor {
			return []oip.Tensor{{Name: "image", Shape: []int{1, 3, layoutInH, layoutInW}, Data: chw}}
		},
		func(string) []oip.OutputSpec {
			specs := make([]oip.OutputSpec, len(layoutOutputs))
			for i, name := range layoutOutputs {
				n := layoutCells(i%4) * layoutClsN
				if i >= 4 {
					n = layoutCells(i%4) * 4 * layoutBins
				}
				specs[i] = oip.OutputSpec{Name: name, MaxElements: n}
			}
			return specs
		})
	if err != nil {
		return scores, regs, fmt.Errorf("layout inference: %w", err)
	}
	for i := 0; i < 4; i++ {
		s, r := res[i], res[4+i]
		if len(s.Data) != layoutCells(i)*layoutClsN || len(r.Data) != layoutCells(i)*4*layoutBins {
			return scores, regs, fmt.Errorf("layout inference: %w: level %d has shapes %v and %v", oip.ErrBadResponse, i, s.Shape, r.Shape)
		}
		scores[i], regs[i] = s.Data, r.Data
	}
	return scores, regs, nil
}

type remoteDet struct{ r *Remote }

func (d *remoteDet) Close() error { return nil }

func (d *remoteDet) Run(ctx context.Context, data []float32, h, w int) (_ []float32, _, _ int, err error) {
	started := d.r.now()
	defer func() { err = d.r.recheckedErr(ctx, StageDet, started, err) }()
	res, err := d.r.infer(ctx, StageDet,
		func(in string) []oip.Tensor {
			return []oip.Tensor{{Name: in, Shape: []int{1, 3, h, w}, Data: data}}
		},
		func(out string) []oip.OutputSpec { return []oip.OutputSpec{{Name: out, MaxElements: h * w}} })
	if err != nil {
		return nil, 0, 0, fmt.Errorf("text detection: %w", err)
	}
	s := res[0].Shape
	if len(s) != 4 || s[0] != 1 || s[1] != 1 || s[2] != h || s[3] != w {
		return nil, 0, 0, fmt.Errorf("text detection: %w: the map is %v for a %dx%d image", oip.ErrBadResponse, s, h, w)
	}
	return res[0].Data, h, w, nil
}

type remoteRec struct{ r *Remote }

func (c *remoteRec) Close() error { return nil }

func (c *remoteRec) Run(ctx context.Context, data []float32, n, w int) (_ []float32, _, _ int, err error) {
	started := c.r.now()
	defer func() { err = c.r.recheckedErr(ctx, StageRec, started, err) }()
	c.r.mu.Lock()
	classes := c.r.recClasses
	c.r.mu.Unlock()
	res, err := c.r.infer(ctx, StageRec,
		func(in string) []oip.Tensor {
			return []oip.Tensor{{Name: in, Shape: []int{n, 3, recHeight, w}, Data: data}}
		},
		func(out string) []oip.OutputSpec {
			// At most one time step per input column.
			return []oip.OutputSpec{{Name: out, MaxElements: n * w * max(classes, 1)}}
		})
	if err != nil {
		return nil, 0, 0, fmt.Errorf("text recognition: %w", err)
	}
	s := res[0].Shape
	if len(s) != 3 || s[0] != n || s[1] < 1 || s[1] > w || (classes > 0 && s[2] != classes) {
		return nil, 0, 0, fmt.Errorf("text recognition: %w: the output is %v for %d lines of width %d and %d classes", oip.ErrBadResponse, s, n, w, classes)
	}
	return res[0].Data, s[1], s[2], nil
}

// Workers is how many calls may be in flight at once (the client's limit).
func (r *Remote) Workers() int { return r.workers() }

// CleanText makes text that came from the server safe to print: one line, no
// control characters, at most n bytes.
func CleanText(s string, n int) string { return clean(s, n) }

// ShapeText formats a tensor shape for messages: [1,1,-1,-1].
func ShapeText(s []int64) string { return shapeText(s) }

// Recheck is for an error that is not an outage but could be the sign of a model that no longer is what the plugin
// probed: a malformed answer (oip.ErrBadResponse, also one the caller found in the tensors: a shape or a class count
// that does not match), or the server refusing the call (HTTP 4xx or 500). Such an error is the page's problem,
// unless the server now serves another model under the name (a rollout while the plugin runs): only the metadata
// tells. Recheck probes it again (since is when the failing call started; a probe that finished after that is
// reused) and returns the outage error when the probe finds a mismatch or any other unusable state: from then on the
// stage runs on the local model (infer_fallback=local) or fails with a 503, and the next probe finds the model again
// when it is back. It returns nil when the probe is fine, and for any other error. A recheck that found nothing
// wrong is not repeated for the same stage within 5 s, so a server that refuses long pages on purpose (the order
// limit) or a model that answers badly now and then costs one probe per 5 s and not one per page.
func (r *Remote) Recheck(ctx context.Context, stage string, since time.Time, err error) error {
	if r == nil || err == nil || !modelMayHaveChanged(err) {
		return nil
	}
	r.nmu.Lock()
	if last, ok := r.rechecked[stage]; ok && r.now().Sub(last) < minReprobe {
		r.nmu.Unlock()
		return nil
	}
	if f := r.flights[stage]; f != nil {
		// A sibling call of the stage is already probing: its answer is this call's answer.
		r.nmu.Unlock()
		select {
		case <-f.done:
			return f.err
		case <-ctx.Done():
			return nil
		}
	}
	f := &recheckFlight{done: make(chan struct{})}
	if r.flights == nil {
		r.flights = map[string]*recheckFlight{}
	}
	r.flights[stage] = f
	r.nmu.Unlock()

	// The probe must not die with the call that asked for it: when one of several calls in flight fails, the
	// caller cancels its siblings, and a cancelled probe learns nothing. It has its own timeout.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout+time.Second)
	perr := r.probeSince(pctx, since)
	cancel()
	switch {
	case perr != nil && errors.Is(perr, oip.ErrInferUnavailable):
		f.err = perr
	case perr == nil:
		r.nmu.Lock()
		if r.rechecked == nil {
			r.rechecked = map[string]time.Time{}
		}
		r.rechecked[stage] = r.now() // only a probe that finished and found the model fine counts
		r.nmu.Unlock()
	}
	r.nmu.Lock()
	delete(r.flights, stage)
	r.nmu.Unlock()
	close(f.done)
	return f.err
}

// recheckFlight is a recheck in progress: the calls of the stage that fail meanwhile wait for it.
type recheckFlight struct {
	done chan struct{}
	err  error
}

func (r *Remote) recheckedErr(ctx context.Context, stage string, since time.Time, err error) error {
	if err == nil {
		return nil
	}
	if rerr := r.Recheck(ctx, stage, since, err); rerr != nil {
		return rerr
	}
	return err
}

// RecheckedErr is recheckedErr for the callers outside this package (the Indra stages).
func (r *Remote) RecheckedErr(ctx context.Context, stage string, since time.Time, err error) error {
	return r.recheckedErr(ctx, stage, since, err)
}

// modelMayHaveChanged reports whether a failed call could be the sign of a model that no longer is what the plugin
// probed: a malformed answer, or the server refusing the call (HTTP 4xx or 500).
func modelMayHaveChanged(err error) bool {
	if errors.Is(err, oip.ErrBadResponse) {
		return true
	}
	var se *oip.StatusError
	return errors.As(err, &se) && se.Code >= 400
}
