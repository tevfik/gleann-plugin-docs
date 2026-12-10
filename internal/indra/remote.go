package indra

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// Indra on an Open Inference server (KServe V2). The detector, the recogniser and the reading-order model can each
// run remotely (stages indra_det, indra_rec, indra_order); the page logic around them (ink maps, line crops, CTC and
// order decoding, line splitting, blocks, Markdown) is the same code as with local sessions. Tensors are FP32, NCHW,
// grey single channel; the tensor names come from the model metadata.
//
// What the server must serve:
//
//	indra_det    one input  [1,1,-1,-1]  the page ink map (0 = paper), height and width multiples of 32; a server
//	             that pads to a compiled canvas pads right and below with 0 and may answer with a bigger map: the
//	             page is its top-left corner
//	             one output [1,C,h/2,w/2] with C >= 3: core logit, distance to top, distance to bottom
//	indra_rec    one input  [1,1,R,-1]   one line crop (R = 96 rows, ink 0..1) at its natural width
//	             one output [1,T,C], [1,1,T,C] or [1,C,1,T] (classes on axis 1, NCHW like the others): per-step class
//	             logits, class 0 the blank (C = the full vocabulary + blank, or the Turkish + English subset). A
//	             server that pads the crop to a compiled width must pad with -1 (the step mask) and may answer with
//	             more steps than the crop has: only the first (w+3)/4 are read
//	indra_order  one input  [1,1,-1,722] one packed row per line: 16 features, line flag, image flag, the
//	             12 x 48 thumbnail, 4 x 32 sin/cos position features
//	             one output [1,N,2N+10] (or [1,N,1,2N+10]): per line the order logits (N), the block class
//	             logits (10) and the same-block logits (N) side by side, or three outputs a, cls and same
//	             ([1,N,N], [1,N,10], [1,N,N]) as the local model has them
//
// A dimension the server declares as -1 gets the natural size; a fixed height, width or line count is refused when
// the model is checked (the plugin neither pads nor resizes to a compiled shape).
const (
	ordTH, ordTW = 12, 48
	ordFreqs     = 16
	ordRow       = nFeats + 2 + ordTH*ordTW + 4*2*ordFreqs // 722
)

// maxDetChannels bounds the detector output the plugin accepts (it reads the first three channels).
const maxDetChannels = 16

// remoteIndra holds the stages of a model that run on the server.
type remoteIndra struct {
	r          *docparser.Remote
	stages     map[string]bool
	classes    string // auto, full or tr-en
	orderLines int    // most lines of one order request
	height     int    // recogniser input rows
	full       int    // classes of the full vocabulary, blank included
	trKeep     []int  // classes of the tr-en subset (class 0 = blank, k = vocabulary entry k-1)
	trErr      error
	warnOnce   sync.Once
	recAxis    atomic.Int32 // the class axis the probe found in the declared recogniser output (layoutSteps, layoutClasses)
}

const (
	layoutSteps   = 1 // classes on the last axis
	layoutClasses = 2 // classes on axis 1 ([1,C,1,T])
)

func (x *remoteIndra) has(stage string) bool { return x != nil && x.stages[stage] }

func (x *remoteIndra) close() {
	if x != nil {
		x.r.Close()
	}
}

// indraStagesOf returns the Indra stages the settings name.
func indraStagesOf(s *docparser.InferSettings) []string {
	_, ind := docparser.SplitStages(s.Stages)
	return ind
}

func newRemoteIndra(m *Model, s *docparser.InferSettings, stages []string) (*remoteIndra, error) {
	x := &remoteIndra{
		stages: map[string]bool{}, classes: s.IndraClasses, orderLines: s.IndraOrderLines,
		height: lineHeight * m.window, full: len(m.chars) + 1,
	}
	if x.classes == "" {
		x.classes = "auto"
	}
	if x.orderLines <= 0 {
		x.orderLines = docparser.DefaultIndraOrderLines
	}
	x.trKeep, x.trErr = subsetKeep(m.chars, trEnTokens)
	cfg := docparser.RemoteConfig{Fallback: s.Fallback, FallbackIdle: s.FallbackIdle, Validators: map[string]docparser.StageValidator{
		docparser.StageIndraDet: x.validateDet, docparser.StageIndraRec: x.validateRec, docparser.StageIndraOrder: x.validateOrder,
	}}
	for _, st := range stages {
		x.stages[st] = true
		name := s.ModelName(st, docparser.OCRProfile{})
		switch st {
		case docparser.StageIndraDet:
			cfg.IndraDet = name
		case docparser.StageIndraRec:
			cfg.IndraRec = name
		case docparser.StageIndraOrder:
			cfg.IndraOrder = name
		}
	}
	c, err := s.Client()
	if err != nil {
		return nil, err
	}
	cfg.Client = c
	if x.r, err = docparser.NewRemote(cfg); err != nil {
		c.Close()
		return nil, err
	}
	return x, nil
}

// subsetKeep maps a subset of the vocabulary to class indices (0 = blank, k = chars[k-1]). The tokens must all be
// in the vocabulary, in its order.
func subsetKeep(chars, tokens []string) ([]int, error) {
	keep := []int{0}
	pos := 0
	for _, t := range tokens {
		i := slices.Index(chars[pos:], t)
		if i < 0 {
			return nil, fmt.Errorf("the vocabulary does not hold the Turkish + English subset (token %q is missing or out of order)", t)
		}
		pos += i + 1
		keep = append(keep, pos)
	}
	return keep, nil
}

// classKeep returns the vocabulary classes a recogniser with nc output classes reads: nil is the full vocabulary,
// else the subset's. The setting (auto, full, tr-en) and the vocabulary must agree with nc.
func (x *remoteIndra) classKeep(nc int) ([]int, error) {
	switch {
	case nc == x.full && x.classes != "tr-en":
		return nil, nil
	case nc == len(trEnTokens)+1 && x.classes != "full":
		if x.trErr != nil {
			return nil, x.trErr
		}
		return x.trKeep, nil
	}
	want := fmt.Sprintf("%d (full vocabulary) or %d (tr-en subset)", x.full, len(trEnTokens)+1)
	switch x.classes {
	case "full":
		want = fmt.Sprintf("%d (full vocabulary)", x.full)
	case "tr-en":
		want = fmt.Sprintf("%d (tr-en subset)", len(trEnTokens)+1)
	}
	return nil, fmt.Errorf("%d classes, expected %s (class setting %q)", nc, want, x.classes)
}

func batchOK(b int64) bool { return b == -1 || b == 1 }

func (x *remoteIndra) modelText(ref oip.ModelRef) string {
	return fmt.Sprintf("remote model %q", docparser.CleanText(ref.String(), 128))
}

func tensorText(model, kind string, t oip.TensorMeta) string {
	return fmt.Sprintf("%s: %s %q", model, kind, docparser.CleanText(t.Name, 128))
}

// oneInput checks FP32 and the one-input shape every Indra stage has; it returns the input.
func oneInput(model string, md *oip.Metadata) (oip.TensorMeta, error) {
	if len(md.Inputs) != 1 {
		return oip.TensorMeta{}, fmt.Errorf("%s has %d inputs; the plugin needs a model with one input", model, len(md.Inputs))
	}
	return md.Inputs[0], nil
}

func fp32(model, kind string, t oip.TensorMeta) error {
	if t.Datatype != "FP32" {
		return fmt.Errorf("%s has datatype %s, the plugin needs FP32", tensorText(model, kind, t), docparser.CleanText(t.Datatype, 16))
	}
	return nil
}

func mismatch(model, kind string, t oip.TensorMeta, want string) error {
	return fmt.Errorf("%s is %s, expected %s", tensorText(model, kind, t), docparser.ShapeText(t.Shape), want)
}

func fixedDim(model string, t oip.TensorMeta, what string) error {
	return fmt.Errorf("%s: input %q is %s; this plugin sends variable %s, and fixed-shape models are not supported",
		model, docparser.CleanText(t.Name, 128), docparser.ShapeText(t.Shape), what)
}

func (x *remoteIndra) validateDet(ref oip.ModelRef, md *oip.Metadata) (docparser.StageNames, error) {
	model := x.modelText(ref)
	in, err := oneInput(model, md)
	if err != nil {
		return docparser.StageNames{}, err
	}
	if len(md.Outputs) != 1 {
		return docparser.StageNames{}, fmt.Errorf("%s has %d outputs; the detector needs one", model, len(md.Outputs))
	}
	out := md.Outputs[0]
	if err := fp32(model, "input", in); err != nil {
		return docparser.StageNames{}, err
	}
	if err := fp32(model, "output", out); err != nil {
		return docparser.StageNames{}, err
	}
	if len(in.Shape) != 4 || !batchOK(in.Shape[0]) || in.Shape[1] != 1 {
		return docparser.StageNames{}, mismatch(model, "input", in, "[1,1,-1,-1]")
	}
	if in.Shape[2] >= 0 || in.Shape[3] >= 0 {
		return docparser.StageNames{}, fixedDim(model, in, "page sizes")
	}
	if len(out.Shape) != 4 || !batchOK(out.Shape[0]) || (out.Shape[1] != -1 && (out.Shape[1] < 3 || out.Shape[1] > maxDetChannels)) {
		return docparser.StageNames{}, mismatch(model, "output", out, fmt.Sprintf("[1,C,-1,-1] with 3 <= C <= %d (core, top, bottom first)", maxDetChannels))
	}
	return docparser.StageNames{In: docparser.CleanText(in.Name, 128), Outs: []string{docparser.CleanText(out.Name, 128)}}, nil
}

func (x *remoteIndra) validateRec(ref oip.ModelRef, md *oip.Metadata) (docparser.StageNames, error) {
	model := x.modelText(ref)
	in, err := oneInput(model, md)
	if err != nil {
		return docparser.StageNames{}, err
	}
	if len(md.Outputs) != 1 {
		return docparser.StageNames{}, fmt.Errorf("%s has %d outputs; the recogniser needs one (the logits)", model, len(md.Outputs))
	}
	out := md.Outputs[0]
	if err := fp32(model, "input", in); err != nil {
		return docparser.StageNames{}, err
	}
	if err := fp32(model, "output", out); err != nil {
		return docparser.StageNames{}, err
	}
	if len(in.Shape) != 4 || !batchOK(in.Shape[0]) || in.Shape[1] != 1 || (in.Shape[2] != -1 && in.Shape[2] != int64(x.height)) {
		return docparser.StageNames{}, mismatch(model, "input", in, fmt.Sprintf("[1,1,%d,-1]", x.height))
	}
	if in.Shape[3] >= 0 {
		return docparser.StageNames{}, fixedDim(model, in, "line widths")
	}
	o := out.Shape
	classes, classMajor, err := x.recDeclaredClasses(o)
	if err != nil {
		return docparser.StageNames{}, mismatch(model, "output", out, err.Error())
	}
	if classes >= 0 {
		if _, err := x.classKeep(int(classes)); err != nil {
			return docparser.StageNames{}, fmt.Errorf("%s: output %q is %s: %w", model, docparser.CleanText(out.Name, 128), docparser.ShapeText(o), err)
		}
	}
	x.recAxis.Store(layoutSteps)
	if classMajor {
		x.recAxis.Store(layoutClasses)
	}
	return docparser.StageNames{In: docparser.CleanText(in.Name, 128), Outs: []string{docparser.CleanText(out.Name, 128)}}, nil
}

// orderOutputs are the three outputs of the local order model, in the order the decoder reads them.
func orderOutputs() []string { return []string{"a", "cls", "same"} }

func (x *remoteIndra) validateOrder(ref oip.ModelRef, md *oip.Metadata) (docparser.StageNames, error) {
	model := x.modelText(ref)
	if len(md.Inputs) != 1 {
		return docparser.StageNames{}, fmt.Errorf("%s has %d inputs; the plugin sends one packed input [1,1,-1,%d] (a mask input of a boolean type cannot be sent as FP32)", model, len(md.Inputs), ordRow)
	}
	in := md.Inputs[0]
	if err := fp32(model, "input", in); err != nil {
		return docparser.StageNames{}, err
	}
	if len(in.Shape) != 4 || !batchOK(in.Shape[0]) || in.Shape[1] != 1 || in.Shape[3] != ordRow {
		return docparser.StageNames{}, mismatch(model, "input", in, fmt.Sprintf("[1,1,-1,%d]", ordRow))
	}
	if in.Shape[2] >= 0 {
		return docparser.StageNames{}, fixedDim(model, in, "line counts")
	}
	for _, o := range md.Outputs {
		if err := fp32(model, "output", o); err != nil {
			return docparser.StageNames{}, err
		}
	}
	names := docparser.StageNames{In: docparser.CleanText(in.Name, 128)}
	switch len(md.Outputs) {
	case 1:
		o := md.Outputs[0]
		if (len(o.Shape) != 3 && len(o.Shape) != 4) || !batchOK(o.Shape[0]) {
			return docparser.StageNames{}, mismatch(model, "output", o, "[1,N,2N+10] or [1,N,1,2N+10]")
		}
		if d := o.Shape[len(o.Shape)-1]; d >= 0 && (d < 14 || d%2 != 0) {
			return docparser.StageNames{}, mismatch(model, "output", o, "a last dimension of 2N+10 (order, class and same-block logits side by side)")
		}
		names.Outs = []string{docparser.CleanText(o.Name, 128)}
	case 3:
		have := map[string]oip.TensorMeta{}
		for _, o := range md.Outputs {
			have[o.Name] = o
		}
		for _, n := range orderOutputs() {
			o, ok := have[n]
			if !ok {
				return docparser.StageNames{}, fmt.Errorf("%s: output %q is missing; with three outputs the plugin needs %v", model, n, orderOutputs())
			}
			if len(o.Shape) < 2 || !batchOK(o.Shape[0]) {
				return docparser.StageNames{}, mismatch(model, "output", o, "[1,N,N] / [1,N,10] / [1,N,N]")
			}
			if d := o.Shape[len(o.Shape)-1]; n == "cls" && d != -1 && d != nClasses {
				return docparser.StageNames{}, mismatch(model, "output", o, fmt.Sprintf("[1,N,%d]", nClasses))
			}
		}
		names.Outs = orderOutputs()
	default:
		return docparser.StageNames{}, fmt.Errorf("%s has %d outputs; the plugin needs one (order, class and same-block logits side by side) or three (a, cls, same)", model, len(md.Outputs))
	}
	return names, nil
}

// callCtx is the context of the page being read.
func (m *Model) callCtx() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

func badResponse(stage, format string, args ...any) error {
	return fmt.Errorf("indra %s: %w: %s", stage, oip.ErrBadResponse, fmt.Sprintf(format, args...))
}

// detect runs the detector on the h x w ink map and returns its [c][h/2][w/2] output.
func (x *remoteIndra) detect(ctx context.Context, ink []float32, h, w int) (out []float32, c, oh, ow int, err error) {
	started := time.Now()
	defer func() { err = x.r.RecheckedErr(ctx, docparser.StageIndraDet, started, err) }()
	oh, ow = h/outStride, w/outStride
	res, err := x.r.Infer(ctx, docparser.StageIndraDet,
		func(n docparser.StageNames) []oip.Tensor {
			return []oip.Tensor{{Name: n.In, Shape: []int{1, 1, h, w}, Data: ink}}
		},
		func(n docparser.StageNames) []oip.OutputSpec {
			// Room for a server that answers at a bucket size larger than the page.
			return []oip.OutputSpec{{Name: n.Outs[0], MaxElements: maxDetChannels * max(4*oh*ow, 1<<20)}}
		})
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("indra det: %w", err)
	}
	s := res[0].Shape
	if len(s) != 4 || s[0] != 1 || s[1] < 3 || s[1] > maxDetChannels || s[2] < oh || s[3] < ow {
		return nil, 0, 0, 0, badResponse("det", "the output is %v for a %dx%d page, expected [1,3..%d,>=%d,>=%d]", s, h, w, maxDetChannels, oh, ow)
	}
	if s[2] == oh && s[3] == ow {
		return res[0].Data, s[1], oh, ow, nil
	}
	// A bucket bigger than the page: the page is its top-left corner.
	c, bh, bw := s[1], s[2], s[3]
	out = make([]float32, c*oh*ow)
	for k := 0; k < c; k++ {
		for y := 0; y < oh; y++ {
			copy(out[(k*oh+y)*ow:(k*oh+y+1)*ow], res[0].Data[(k*bh+y)*bw:(k*bh+y)*bw+ow])
		}
	}
	return out, c, oh, ow, nil
}

// recLine reads one line crop (height x w) and returns its logits [steps][nc] and the class map (nil = identity).
func (x *remoteIndra) recLine(ctx context.Context, crop []float32, height, w int) (logits []float32, steps, nc int, keep []int, err error) {
	started := time.Now()
	defer func() { err = x.r.RecheckedErr(ctx, docparser.StageIndraRec, started, err) }()
	res, err := x.r.Infer(ctx, docparser.StageIndraRec,
		func(n docparser.StageNames) []oip.Tensor {
			return []oip.Tensor{{Name: n.In, Shape: []int{1, 1, height, w}, Data: crop}}
		},
		func(n docparser.StageNames) []oip.OutputSpec {
			// At most one step per two columns (the model's stride is 4), plus a margin; a server that pads to a
			// compiled width answers with more steps than the crop has.
			return []oip.OutputSpec{{Name: n.Outs[0], MaxElements: (max(w, 2048)/2 + 2) * x.full}}
		})
	if err != nil {
		return nil, 0, 0, nil, fmt.Errorf("indra rec: %w", err)
	}
	s := res[0].Shape
	steps, nc, classMajor, ok := recResponseAxes(s)
	if want := x.recAxis.Load(); ok && want != 0 && (want == layoutClasses) != classMajor {
		return nil, 0, 0, nil, badResponse("rec", "the output is %v, but the model declared its classes on the %s axis", s, map[bool]string{false: "last", true: "second"}[want == layoutClasses])
	}
	if !ok {
		return nil, 0, 0, nil, badResponse("rec", "the output is %v, expected [1,steps,classes], [1,1,steps,classes] or [1,classes,1,steps]", s)
	}
	if keep, err = x.classKeep(nc); err != nil {
		return nil, 0, 0, nil, badResponse("rec", "the output is %v: %v", s, err)
	}
	data := res[0].Data
	if classMajor { // [classes][steps] to [steps][classes]
		t := make([]float32, len(data))
		for c := 0; c < nc; c++ {
			for st := 0; st < steps; st++ {
				t[st*nc+c] = data[c*steps+st]
			}
		}
		data = t
	}
	return data, steps, nc, keep, nil
}

// recDeclaredClasses reads the declared output shape of a recogniser: [b,T,C] and [1,1,T,C] have the classes on the
// last axis, [1,C,1,T] (NCHW, as the detector and order outputs) on axis 1. It returns the declared class count (-1
// = variable), whether the output is class-major, or an error for a shape in which the class axis cannot be told.
// A fully dynamic [1,-1,-1,C] is steps-major when C is a class count the plugin knows.
func (x *remoteIndra) recDeclaredClasses(o []int64) (classes int64, classMajor bool, err error) {
	bad := errors.New("[1,-1,classes], [1,1,-1,classes] or [1,classes,1,-1] (the axis of the classes must be unambiguous)")
	switch {
	case len(o) == 3 && batchOK(o[0]):
		return o[2], false, nil
	case len(o) == 4 && batchOK(o[0]) && o[1] == 1:
		return o[3], false, nil
	case len(o) == 4 && batchOK(o[0]) && o[2] == 1 && o[1] > 1:
		return o[1], true, nil
	case len(o) == 4 && batchOK(o[0]) && o[2] == 1 && o[1] == -1 && o[3] == -1:
		return -1, true, nil
	case len(o) == 4 && batchOK(o[0]) && o[1] == -1 && o[2] != 1 && o[3] >= 0:
		if _, cerr := x.classKeep(int(o[3])); cerr == nil {
			return o[3], false, nil
		}
	}
	return 0, false, bad
}

// recResponseAxes reads an answer's shape: steps, classes and whether it is class-major ([1,C,1,T]).
func recResponseAxes(s []int) (steps, nc int, classMajor, ok bool) {
	switch {
	case len(s) == 3 && s[0] == 1 && s[1] >= 1:
		return s[1], s[2], false, true
	case len(s) == 4 && s[0] == 1 && s[1] == 1 && s[2] >= 1:
		return s[2], s[3], false, true
	case len(s) == 4 && s[0] == 1 && s[1] > 1 && s[2] == 1 && s[3] >= 1:
		return s[3], s[1], true, true
	}
	return 0, 0, false, false
}

// recLineFn reads one line crop and returns its logits (see remoteIndra.recLine).
type recLineFn func(ctx context.Context, crop []float32, height, w int) (logits []float32, steps, nc int, keep []int, err error)

// recognizeRemote reads every line crop on the server.
func (m *Model) recognizeRemote(lines []Line, crops [][]float32, widths, single []int, height int) error {
	return m.recognizeLines(lines, crops, widths, single, height, m.rem.recLine)
}

// recognizeLines reads every line crop with read, one call per line, at most the client's in-flight limit at once.
// A failure that every line would hit (server down, model gone) wins over a failure of one line.
func (m *Model) recognizeLines(lines []Line, crops [][]float32, widths, single []int, height int, read recLineFn) error {
	ctx, cancel := context.WithCancel(m.callCtx())
	defer cancel()
	var (
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
		jobs  = make(chan int)
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil || (errors.Is(err, oip.ErrInferUnavailable) && !errors.Is(first, oip.ErrInferUnavailable)) {
			first = err
		}
		cancel()
	}
	for k := 0; k < min(m.rem.r.Workers(), len(crops)); k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx.Err() != nil {
					continue
				}
				func() {
					// A panic fails this page, not the plugin (a goroutine's panic would end the process with
					// every conversion in flight); the worker keeps draining jobs so the sender never blocks.
					defer func() {
						if r := recover(); r != nil {
							fail(fmt.Errorf("indra: line %d: internal error (panic): %v", j, r))
						}
					}()
					lg, steps, nc, keep, err := read(ctx, crops[j], height, widths[j])
					if err != nil {
						fail(err)
						return
					}
					n := min(steps, recSteps(widths[j]))
					kept, at, c := ctcDecode(lg[:n*nc], nc)
					if keep != nil {
						for i, id := range kept {
							kept[i] = int64(keep[id])
						}
					}
					m.fillLine(&lines[j], lines[j].Box, single[j], kept, at, c, float64(widths[j])/float64(n))
				}()
			}
		}()
	}
	for j := range crops {
		jobs <- j
	}
	close(jobs)
	wg.Wait()
	if first != nil {
		if perr := m.callCtx().Err(); perr != nil {
			return perr
		}
	}
	return first
}

// recSteps is the recogniser's step count for a crop width (its stride is 4; the model's own length formula).
func recSteps(width int) int { return (width + 3) / 4 }

// packOrderRows builds the packed input of the remote order model: per line 16 features, the line flag and the
// image flag (both 1), the 12 x 48 thumbnail and the sin/cos of the four box corners (the first four features)
// at 16 frequencies pi/2 * 2^k, per corner 16 sines then 16 cosines, computed in float32 as the model's training
// code does (a half-precision phase loses the high frequencies).
func packOrderRows(feats, thumbs []float32, n int) []float32 {
	in := make([]float32, n*ordRow)
	for i := 0; i < n; i++ {
		row := in[i*ordRow : (i+1)*ordRow]
		f := feats[i*nFeats : (i+1)*nFeats]
		copy(row, f)
		row[nFeats], row[nFeats+1] = 1, 1
		copy(row[nFeats+2:], thumbs[i*ordTH*ordTW:(i+1)*ordTH*ordTW])
		p := row[nFeats+2+ordTH*ordTW:]
		for c := 0; c < 4; c++ {
			for k := 0; k < ordFreqs; k++ {
				a := float64(f[c] * float32(math.Pi/2*math.Pow(2, float64(k))))
				p[c*2*ordFreqs+k] = float32(math.Sin(a))
				p[c*2*ordFreqs+ordFreqs+k] = float32(math.Cos(a))
			}
		}
	}
	return in
}

// order runs the remote order model on n lines and returns the order, class and same-block logits as [n][n],
// [n][nClasses] and [n][n], row-major.
func (x *remoteIndra) order(ctx context.Context, feats, thumbs []float32, n int) (a, cls, same []float32, err error) {
	started := time.Now()
	defer func() { err = x.r.RecheckedErr(ctx, docparser.StageIndraOrder, started, err) }()
	// A server may answer at a bucket size N >= n (it pads the lines): the caps allow up to the line limit.
	big := max(n, x.orderLines)
	res, err := x.r.Infer(ctx, docparser.StageIndraOrder,
		func(nm docparser.StageNames) []oip.Tensor {
			return []oip.Tensor{{Name: nm.In, Shape: []int{1, 1, n, ordRow}, Data: packOrderRows(feats, thumbs, n)}}
		},
		func(nm docparser.StageNames) []oip.OutputSpec {
			if len(nm.Outs) == 1 {
				return []oip.OutputSpec{{Name: nm.Outs[0], MaxElements: big * (2*big + nClasses)}}
			}
			return []oip.OutputSpec{{Name: nm.Outs[0], MaxElements: big * big}, {Name: nm.Outs[1], MaxElements: big * nClasses}, {Name: nm.Outs[2], MaxElements: big * big}}
		})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("indra order: %w", err)
	}
	// lead reads [1, N, cols] or [1, N, 1, cols] and returns N (>= n lines) and cols.
	lead := func(s []int) (N, cols int, ok bool) {
		switch {
		case len(s) == 3 && s[0] == 1:
			N, cols = s[1], s[2]
		case len(s) == 4 && s[0] == 1 && s[2] == 1:
			N, cols = s[1], s[3]
		default:
			return 0, 0, false
		}
		return N, cols, N >= n
	}
	if len(res) == 3 {
		N0, c0, ok0 := lead(res[0].Shape)
		N1, c1, ok1 := lead(res[1].Shape)
		N2, c2, ok2 := lead(res[2].Shape)
		if !ok0 || !ok1 || !ok2 || N0 != N1 || N0 != N2 || c0 != N0 || c1 != nClasses || c2 != N0 {
			return nil, nil, nil, badResponse("order", "the outputs are %v, %v and %v for %d lines", res[0].Shape, res[1].Shape, res[2].Shape, n)
		}
		a, cls, same = make([]float32, n*n), make([]float32, n*nClasses), make([]float32, n*n)
		for i := 0; i < n; i++ {
			copy(a[i*n:(i+1)*n], res[0].Data[i*N0:i*N0+n])
			copy(cls[i*nClasses:(i+1)*nClasses], res[1].Data[i*nClasses:(i+1)*nClasses])
			copy(same[i*n:(i+1)*n], res[2].Data[i*N0:i*N0+n])
		}
		return a, cls, same, nil
	}
	N, width, ok := lead(res[0].Shape)
	if !ok || width != 2*N+nClasses {
		return nil, nil, nil, badResponse("order", "the output is %v for %d lines, expected [1,N,2N+%d] with N >= %d", res[0].Shape, n, nClasses, n)
	}
	// Row-major: line i, column j is at i*width+j; the columns are a (N) | cls | same (N). Lines past n are padding.
	d := res[0].Data
	a, cls, same = make([]float32, n*n), make([]float32, n*nClasses), make([]float32, n*n)
	for i := 0; i < n; i++ {
		row := d[i*width : (i+1)*width]
		copy(a[i*n:], row[:n])
		copy(cls[i*nClasses:], row[N:N+nClasses])
		copy(same[i*n:], row[N+nClasses:N+nClasses+n])
	}
	return a, cls, same, nil
}

// refused reports whether a server answer means it will not take this request (a line limit, a size limit) rather
// than that the server is unusable.
func refused(err error) bool {
	var se *oip.StatusError
	if errors.Is(err, oip.ErrInferUnavailable) || !errors.As(err, &se) {
		return false
	}
	return se.Code == http.StatusBadRequest || se.Code == http.StatusRequestEntityTooLarge || se.Code == http.StatusUnprocessableEntity
}

// orderLogits returns the order, class and same-block logits of the lines: from the server when the order stage is
// remote and the page is within the line limit, else from the local model. A page over the limit, or one the server
// refuses (HTTP 400, 413 or 422), goes to the local model: the pairwise order is global, so splitting the page into
// chunks would change it. A server that is down or does not match fails the page.
func (m *Model) orderLogits(g *Gray, lines []Line, feats []float32) (a, cls, same []float32, err error) {
	n := len(lines)
	var fellBack error // the outage that sent this page to the local order model
	if m.rem.has(docparser.StageIndraOrder) {
		if n <= m.rem.orderLines {
			thumbs := lineThumbs(g, lines, ordTH, ordTW)
			var rerr error
			a, cls, same, rerr = m.rem.order(m.callCtx(), feats, thumbs, n)
			switch {
			case rerr == nil:
				m.rem.r.NoteStage(docparser.StageIndraOrder, nil)
				return a, cls, same, nil
			case m.rem.r.UsesLocalFallback(m.callCtx(), rerr):
				// The server is unavailable: the local model orders the page (infer_fallback=local).
				if lerr := m.ensureLocalOrder(); lerr != nil {
					return nil, nil, nil, docparser.FallbackFailed("indra order", rerr, lerr)
				}
				m.rem.r.NoteStage(docparser.StageIndraOrder, rerr)
				fellBack = rerr
			case !refused(rerr):
				return nil, nil, nil, rerr
			default:
				m.rem.warnOnce.Do(func() {
					log.Printf("[indra] the server refused a reading-order request of %d lines (%v); such pages are ordered by the local model", n, rerr)
				})
			}
		}
		if lerr := m.ensureLocalOrder(); lerr != nil {
			return nil, nil, nil, fmt.Errorf("%w: %d lines are over what the server orders (limit %d or refused) and the local order model is not available: %w", ErrOrderLimit, n, m.rem.orderLines, lerr)
		}
	}
	if m.orderLocal != nil {
		a, cls, same, err = m.orderLocal(g, lines, feats)
	} else {
		a, cls, same, err = m.orderORT(g, lines, feats)
	}
	if err != nil && fellBack != nil {
		err = docparser.FallbackRunFailed("indra order", fellBack, err)
	}
	return a, cls, same, err
}

// ensureLocalOrder opens the local order model when a page needs it. A failed open is not remembered, so a model
// installed afterwards is found by the next page.
func (m *Model) ensureLocalOrder() error {
	m.localMu.Lock()
	defer m.localMu.Unlock()
	if m.orderLocal != nil || m.order != nil {
		return nil
	}
	if err := m.localPreflight("order"); err != nil {
		return err
	}
	if err := m.openOrder(); err != nil {
		return err
	}
	m.fbOpened[2] = true
	return nil
}

// ensureLocalDet opens the local detector for an outage of the remote one.
func (m *Model) ensureLocalDet() error {
	m.localMu.Lock()
	defer m.localMu.Unlock()
	if m.detLocal != nil || m.det != nil {
		return nil
	}
	if err := m.localPreflight("det"); err != nil {
		return err
	}
	if err := m.openDet(); err != nil {
		return err
	}
	m.fbOpened[0] = true
	return nil
}

// ensureLocalRec opens the local recogniser for an outage of the remote one.
func (m *Model) ensureLocalRec() error {
	m.localMu.Lock()
	defer m.localMu.Unlock()
	if m.recLocal != nil || m.rec != nil {
		return nil
	}
	if err := m.localPreflight("rec"); err != nil {
		return err
	}
	if err := m.openRec(); err != nil {
		return err
	}
	m.fbOpened[1] = true
	return nil
}

// localPreflight checks that the local model file of a stage and ONNX Runtime are installed, so that the error of
// a fallback that cannot run names the missing file (and never reaches a download).
func (m *Model) localPreflight(name string) error {
	var specs []docparser.ModelSpec
	for _, sp := range Models() {
		if sp.Name == name {
			specs = append(specs, sp)
		}
	}
	return docparser.FallbackMissingError(m.dir, specs, true, "gleann-plugin-docs models download --indra")
}

// closeFallback closes the local sessions that an outage opened (not those of stages that always run locally). The
// caller holds the parser's lock: no page is running on them.
func (m *Model) closeFallback() {
	m.localMu.Lock()
	defer m.localMu.Unlock()
	if m.fbOpened[0] && m.det != nil {
		m.det.Destroy()
		m.det = nil
	}
	if m.fbOpened[1] && m.rec != nil {
		m.rec.Destroy()
		m.rec = nil
	}
	if m.fbOpened[2] && m.order != nil {
		m.order.Destroy()
		m.order = nil
	}
	m.fbOpened = [3]bool{}
}

// fallbackLoaded reports whether an outage opened a local session that is still open.
func (m *Model) fallbackLoaded() bool {
	m.localMu.Lock()
	defer m.localMu.Unlock()
	return m.fbOpened[0] || m.fbOpened[1] || m.fbOpened[2]
}
