package indra

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// The tr-en class list is part of the contract with a server that serves the reduced recogniser: pin it.
func TestTrEnTokensPinned(t *testing.T) {
	if len(trEnTokens) != 346 { // 347 classes with the blank
		t.Fatalf("%d tokens, want 346", len(trEnTokens))
	}
	if trEnTokens[0] != " " || trEnTokens[len(trEnTokens)-1] != `\ ` {
		t.Fatalf("first %q last %q", trEnTokens[0], trEnTokens[len(trEnTokens)-1])
	}
	sum := sha256.Sum256([]byte(strings.Join(trEnTokens, "\n")))
	if got := fmt.Sprintf("%x", sum); got != "e002e81ed04a55f9547ef5f19ad49e67234b9781777b2cc6773c1aafd06b5285" {
		t.Fatalf("sha256 of the joined tokens = %s", got)
	}
}

// fakeVocab is a vocabulary that holds the subset in order with extra entries between.
func fakeVocab() []string {
	var v []string
	for i, tk := range trEnTokens {
		if i%3 == 0 {
			v = append(v, fmt.Sprintf("x%d", i))
		}
		v = append(v, tk)
	}
	return v
}

func TestSubsetKeep(t *testing.T) {
	chars := fakeVocab()
	keep, err := subsetKeep(chars, trEnTokens)
	if err != nil || len(keep) != len(trEnTokens)+1 || keep[0] != 0 {
		t.Fatalf("keep: %d, %v", len(keep), err)
	}
	for i, k := range keep[1:] {
		if chars[k-1] != trEnTokens[i] {
			t.Fatalf("class %d is %q, want %q", k, chars[k-1], trEnTokens[i])
		}
	}
	if _, err := subsetKeep(chars[:100], trEnTokens); err == nil {
		t.Error("a vocabulary without the tokens was accepted")
	}
	rev := slices.Clone(chars)
	slices.Reverse(rev)
	if _, err := subsetKeep(rev, trEnTokens); err == nil {
		t.Error("a vocabulary with the tokens in another order was accepted")
	}
}

// --- fake Indra-shaped models ---------------------------------------------------------------------------------

func tmeta(name string, shape ...int64) oip.TensorMeta {
	return oip.TensorMeta{Name: name, Datatype: "FP32", Shape: shape}
}

// detModel marks every pixel with ink as core of a line of 24 rows: top and bottom distance 12.
func detModel() *oiptest.Model { return detModelWith(0, 0) }

// detModelWith answers at a bucket of padH x padW pixels more than the page; the part outside the page is filled with
// core, so a client that does not cut the page out of the corner misreads it.
func detModelWith(padH, padW int) *oiptest.Model {
	return &oiptest.Model{
		Inputs: []oip.TensorMeta{tmeta("x", 1, 1, -1, -1)}, Outputs: []oip.TensorMeta{tmeta("out", 1, 3, -1, -1)},
		Infer: func(in map[string]oip.Tensor) ([]oip.Tensor, error) {
			x := in["x"]
			h, w := x.Shape[2], x.Shape[3]
			oh, ow := h/2, w/2
			bh, bw := oh+padH/2, ow+padW/2
			out := make([]float32, 3*bh*bw)
			for y := 0; y < bh; y++ {
				for xx := 0; xx < bw; xx++ {
					p := y*bw + xx
					if y >= oh || xx >= ow {
						out[p], out[bh*bw+p], out[2*bh*bw+p] = 5, 12, 12
						continue
					}
					out[p] = -5
					for dx := -4; dx <= 4; dx++ { // strokes of a line are a few columns apart
						if c := 2*xx + dx; c >= 0 && c < w && x.Data[(2*y)*w+c] > 0.05 {
							out[p] = 5
						}
					}
					out[bh*bw+p], out[2*bh*bw+p] = 12, 12
				}
			}
			return []oip.Tensor{{Name: "out", Shape: []int{1, 3, bh, bw}, Data: out}}, nil
		}}
}

var lineTexts = []string{"", "aaş", "bbb", "ccc"} // by the line's grey level k (ink k*60/255)

// recModel reads a line's identity k from the darkest ink of the crop and spells lineTexts[k] with nc classes.
func recModel(chars []string, nc int, bad *atomic.Bool) *oiptest.Model {
	return recModelWith(chars, nc, bad, false, 0)
}

// recModelWith can answer class-major ([1,C,1,T], NCHW) and with extra steps past the crop's own (a server that
// pads the crop to a compiled width).
func recModelWith(chars []string, nc int, bad *atomic.Bool, classMajor bool, extra int) *oiptest.Model {
	out := tmeta("logits", 1, -1, int64(nc))
	if classMajor {
		out = tmeta("logits", 1, int64(nc), 1, -1)
	}
	return &oiptest.Model{
		Inputs: []oip.TensorMeta{tmeta("xs", 1, 1, 96, -1)}, Outputs: []oip.TensorMeta{out},
		Infer: func(in map[string]oip.Tensor) ([]oip.Tensor, error) {
			x := in["xs"]
			if len(x.Shape) != 4 || x.Shape[0] != 1 || x.Shape[1] != 1 || x.Shape[2] != 96 {
				return nil, fmt.Errorf("want xs [1,1,96,W], got %v", x.Shape)
			}
			w := x.Shape[3]
			mx := float32(0)
			for _, v := range x.Data {
				mx = max(mx, v)
			}
			k := int(math.Round(float64(mx) * 255 / 60))
			if k < 1 || k >= len(lineTexts) {
				return nil, fmt.Errorf("no line %d", k)
			}
			steps := (w+3)/4 + extra
			if bad != nil && bad.Load() {
				return []oip.Tensor{{Name: "logits", Shape: []int{1, steps, nc + 1}, Data: make([]float32, steps*(nc+1))}}, nil
			}
			data := make([]float32, steps*nc)
			for t := 0; t < steps; t++ {
				data[t*nc] = 10
			}
			for i, r := range []rune(lineTexts[k]) {
				var c int
				if nc == len(trEnTokens)+1 {
					c = slices.Index(trEnTokens, string(r)) + 1
				} else {
					c = slices.Index(chars, string(r)) + 1
				}
				t := 1 + 2*i
				data[t*nc], data[t*nc+c] = 0, 10
			}
			if classMajor {
				t := make([]float32, len(data))
				for st := 0; st < steps; st++ {
					for c := 0; c < nc; c++ {
						t[c*steps+st] = data[st*nc+c]
					}
				}
				return []oip.Tensor{{Name: "logits", Shape: []int{1, nc, 1, steps}, Data: t}}, nil
			}
			return []oip.Tensor{{Name: "logits", Shape: []int{1, steps, nc}, Data: data}}, nil
		}}
}

// orderModel orders by the line's top (feature 1): i before j when its top is higher. limit > 0 refuses more lines
// with HTTP 400. split serves the three outputs of the local model instead of one.
func orderModel(limit int, split bool) *oiptest.Model { return orderModelWith(limit, split, 0) }

// orderModelWith answers for N = n + pad lines (the server pads to a bucket); the padding rows hold junk.
func orderModelWith(limit int, split bool, pad int) *oiptest.Model {
	m := &oiptest.Model{Inputs: []oip.TensorMeta{tmeta("xs", 1, 1, -1, ordRow)}}
	if split {
		m.Outputs = []oip.TensorMeta{tmeta("a", 1, -1, -1), tmeta("cls", 1, -1, nClasses), tmeta("same", 1, -1, -1)}
	} else {
		m.Outputs = []oip.TensorMeta{tmeta("out", 1, -1, -1)}
	}
	m.Infer = func(in map[string]oip.Tensor) ([]oip.Tensor, error) {
		x := in["xs"]
		n := x.Shape[2]
		if limit > 0 && n > limit {
			return nil, fmt.Errorf("at most %d lines per request", limit)
		}
		real := n
		n += pad
		a, cls, same := make([]float32, n*n), make([]float32, n*nClasses), make([]float32, n*n)
		for i := range a {
			a[i], same[i] = 777, 777 // padding
		}
		for i := 0; i < real; i++ {
			yi := x.Data[i*ordRow+1]
			cls[i*nClasses] = 3
			for j := 0; j < real; j++ {
				yj := x.Data[j*ordRow+1]
				a[i*n+j] = (yj - yi) * 100
				same[i*n+j] = 0
				if i != j {
					same[i*n+j] = -5
				}
			}
		}
		if split {
			return []oip.Tensor{{Name: "a", Shape: []int{1, n, n}, Data: a}, {Name: "cls", Shape: []int{1, n, nClasses}, Data: cls},
				{Name: "same", Shape: []int{1, n, n}, Data: same}}, nil
		}
		w := 2*n + nClasses
		out := make([]float32, n*w)
		for i := 0; i < n; i++ {
			copy(out[i*w:], a[i*n:(i+1)*n])
			copy(out[i*w+n:], cls[i*nClasses:(i+1)*nClasses])
			copy(out[i*w+n+nClasses:], same[i*n:(i+1)*n])
		}
		return []oip.Tensor{{Name: "out", Shape: []int{1, n, 1, w}, Data: out}}, nil
	}
	return m
}

type rig struct {
	srv   *oiptest.Server
	m     *Model
	chars []string
}

type rigOpts struct {
	nc         int // recogniser classes (0 = the tr-en subset)
	classes    string
	orderLines int
	stages     []string
	models     map[string]*oiptest.Model
	fallback   string // infer_fallback (empty = error, as before the setting existed)
	inflight   int    // calls in flight (0 = 4)
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	chars := fakeVocab()
	if o.nc == 0 {
		o.nc = len(trEnTokens) + 1
	}
	if o.stages == nil {
		o.stages = docparser.IndraStages
	}
	if o.inflight == 0 {
		o.inflight = 4
	}
	models := map[string]*oiptest.Model{"indra_det": detModel(), "indra_rec": recModel(chars, o.nc, nil), "indra_order": orderModel(0, false)}
	for k, v := range o.models {
		models[k] = v
	}
	srv := oiptest.New(t, models)
	s := &docparser.InferSettings{URL: srv.URL, Stages: o.stages, Models: map[string]string{}, Timeout: 20 * time.Second, MaxInflight: o.inflight,
		MaxResponseMB: 64, IndraClasses: o.classes, IndraOrderLines: o.orderLines, Fallback: o.fallback}
	m := &Model{chars: chars, window: 3, longSide: 640}
	var err error
	if m.rem, err = newRemoteIndra(m, s, o.stages); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return &rig{srv: srv, m: m, chars: chars}
}

func (g *rig) probe(t *testing.T) {
	t.Helper()
	if err := g.m.rem.r.Probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
}

// --- metadata validation ----------------------------------------------------------------------------------------

func TestValidateMetadata(t *testing.T) {
	x := &remoteIndra{classes: "auto", full: 1000, height: 96, trKeep: []int{0}}
	ref, _ := oip.ParseModelRef("m")
	md := func(in []oip.TensorMeta, out ...oip.TensorMeta) *oip.Metadata {
		return &oip.Metadata{Inputs: in, Outputs: out}
	}
	f64 := func(t oip.TensorMeta) oip.TensorMeta { t.Datatype = "FP64"; return t }
	one := func(t oip.TensorMeta) []oip.TensorMeta { return []oip.TensorMeta{t} }
	type tc struct {
		name string
		v    func(oip.ModelRef, *oip.Metadata) (docparser.StageNames, error)
		md   *oip.Metadata
		want string // "" = accepted
	}
	x2 := &remoteIndra{classes: "full", full: 1000, height: 96}
	x3 := &remoteIndra{classes: "tr-en", full: 1000, height: 96, trKeep: make([]int, 347)}
	x4 := &remoteIndra{classes: "auto", full: 1000, height: 96, trKeep: make([]int, 347)}
	cases := []tc{
		{"det ok", x.validateDet, md(one(tmeta("x", 1, 1, -1, -1)), tmeta("out", 1, 3, -1, -1)), ""},
		{"det batch -1", x.validateDet, md(one(tmeta("x", -1, 1, -1, -1)), tmeta("out", -1, -1, -1, -1)), ""},
		{"det two inputs", x.validateDet, md([]oip.TensorMeta{tmeta("x", 1, 1, -1, -1), tmeta("y", 1)}, tmeta("out", 1, 3, -1, -1)), "2 inputs"},
		{"det wrong datatype", x.validateDet, md(one(f64(tmeta("x", 1, 1, -1, -1))), tmeta("out", 1, 3, -1, -1)), "FP64"},
		{"det colour", x.validateDet, md(one(tmeta("x", 1, 3, -1, -1)), tmeta("out", 1, 3, -1, -1)), "[1,1,-1,-1]"},
		{"det fixed", x.validateDet, md(one(tmeta("x", 1, 1, 1024, 736)), tmeta("out", 1, 3, 512, 368)), "fixed-shape"},
		{"det two channels", x.validateDet, md(one(tmeta("x", 1, 1, -1, -1)), tmeta("out", 1, 2, -1, -1)), "3 <= C"},
		{"det two outputs", x.validateDet, md(one(tmeta("x", 1, 1, -1, -1)), tmeta("o", 1), tmeta("p", 1)), "2 outputs"},
		{"rec ok", x.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", 1, -1, 1000)), ""},
		{"rec ok rank 4, any classes", x.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", 1, 1, -1, -1)), ""},
		{"rec wrong rows", x.validateRec, md(one(tmeta("xs", 1, 1, 32, -1)), tmeta("l", 1, -1, 1000)), "[1,1,96,-1]"},
		{"rec fixed width", x.validateRec, md(one(tmeta("xs", 1, 1, 96, 320)), tmeta("l", 1, 80, 1000)), "fixed-shape"},
		{"rec wrong classes", x.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", 1, -1, 123)), "123 classes"},
		{"rec rank 2 output", x.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", -1, 1000)), "classes]"},
		{"rec wrong output datatype", x.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), f64(tmeta("l", 1, -1, 1000))), "FP64"},
		{"rec tr-en count with auto", x4.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", 1, -1, 347)), ""},
		{"rec tr-en count, setting full", x2.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", 1, -1, 347)), "347 classes"},
		{"rec full count, setting tr-en", x3.validateRec, md(one(tmeta("xs", 1, 1, 96, -1)), tmeta("l", 1, -1, 1000)), "1000 classes"},
		{"order ok", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 722)), tmeta("o", 1, -1, 1, -1)), ""},
		{"order ok split", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 722)), tmeta("a", 1, -1, -1), tmeta("cls", 1, -1, 10), tmeta("same", 1, -1, -1)), ""},
		{"order four inputs", x.validateOrder, md([]oip.TensorMeta{tmeta("feats", 1, -1, 16), tmeta("mask", 1, -1), tmeta("thumbs", 1), tmeta("has_img", 1)}, tmeta("o", 1, -1, -1)), "4 inputs"},
		{"order wrong row", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 700)), tmeta("o", 1, -1, -1)), "722"},
		{"order fixed lines", x.validateOrder, md(one(tmeta("xs", 1, 1, 256, 722)), tmeta("o", 1, 256, 522)), "fixed-shape"},
		{"order odd width", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 722)), tmeta("o", 1, -1, 521)), "2N+10"},
		{"order two outputs", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 722)), tmeta("a", 1, -1, -1), tmeta("b", 1, -1, -1)), "2 outputs"},
		{"order missing name", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 722)), tmeta("a", 1, -1, -1), tmeta("cls", 1, -1, 10), tmeta("other", 1, -1, -1)), `"same"`},
		{"order wrong cls", x.validateOrder, md(one(tmeta("xs", 1, 1, -1, 722)), tmeta("a", 1, -1, -1), tmeta("cls", 1, -1, 9), tmeta("same", 1, -1, -1)), "[1,N,10]"},
	}
	for _, c := range cases {
		_, err := c.v(ref, c.md)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: rejected: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want an error with %q", c.name, err, c.want)
		}
	}
}

// A server that serves a bad model fails the probe as a model mismatch (ErrInferUnavailable) at start.
func TestProbeRejectsMismatchedModel(t *testing.T) {
	bad := detModel()
	bad.Inputs = []oip.TensorMeta{tmeta("x", 1, 3, -1, -1)}
	g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_det": bad}})
	err := g.m.rem.r.Probe(context.Background())
	if !errors.Is(err, oip.ErrInferUnavailable) || !strings.Contains(err.Error(), "[1,1,-1,-1]") {
		t.Fatalf("probe = %v", err)
	}
}

// --- packed order rows ------------------------------------------------------------------------------------------

func TestPackOrderRows(t *testing.T) {
	if ordRow != 722 {
		t.Fatal("ordRow")
	}
	feats := make([]float32, 2*nFeats)
	thumbs := make([]float32, 2*ordTH*ordTW)
	for i := range feats {
		feats[i] = float32(i%7) / 8
	}
	for i := range thumbs {
		thumbs[i] = float32(i%5) / 5
	}
	rows := packOrderRows(feats, thumbs, 2)
	if len(rows) != 2*722 {
		t.Fatal(len(rows))
	}
	r1 := rows[722:]
	if !slices.Equal(r1[:16], feats[16:32]) || r1[16] != 1 || r1[17] != 1 || !slices.Equal(r1[18:18+576], thumbs[576:]) {
		t.Fatal("row layout: features, flags, thumbnail")
	}
	p := r1[18+576:]
	// corner 0 is x0 = feats[16] = 2/8; frequency k has the phase 0.25 * pi/2 * 2^k.
	if want := float32(math.Sin(float64(float32(0.25) * float32(math.Pi/2)))); p[0] != want {
		t.Errorf("sin = %v, want %v", p[0], want)
	}
	if want := float32(math.Cos(float64(float32(0.25) * float32(math.Pi/2*2)))); p[16+1] != want {
		t.Errorf("cos at k=1 = %v, want %v", p[17], want)
	}
	// Golden: the sha256 of the packed rows of this fixed input.
	h := sha256.New()
	for _, v := range rows {
		_ = binary.Write(h, binary.LittleEndian, math.Float32bits(v))
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != goldenRows {
		t.Errorf("packed rows hash = %s", got)
	}
}

const goldenRows = "a960ffab44808f7b0e5d777ecdd1f3f8076b1b1fd0d2a7dc1e4d88c8edd2e990"

// --- reading order ----------------------------------------------------------------------------------------------

func orderPage(tops []float64) (*Gray, []Line) {
	g := &Gray{W: 640, H: 800, Pix: make([]uint8, 640*800)}
	for i := range g.Pix {
		g.Pix[i] = 255
	}
	lines := make([]Line, len(tops))
	for i, y := range tops {
		lines[i] = Line{Box: Box{X0: 50, Y0: y, X1: 500, Y1: y + 20}, Text: "line"}
	}
	return g, lines
}

func byTop(tops []float64, desc bool) []int {
	idx := make([]int, len(tops))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		if desc {
			return int(tops[b] - tops[a])
		}
		return int(tops[a] - tops[b])
	})
	return idx
}

func orderCount(g *rig) int { return g.srv.Count(http.MethodPost, "/indra_order/infer") }

func TestRemoteOrderBothOutputForms(t *testing.T) {
	tops := []float64{300, 100, 500, 200, 400, 600}
	want := byTop(tops, false)
	for _, split := range []bool{false, true} {
		g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_order": orderModel(0, split)}})
		page, lines := orderPage(tops)
		lay, err := g.m.ReadingOrder(page, lines)
		if err != nil {
			t.Fatalf("split=%v: %v", split, err)
		}
		if !slices.Equal(lay.Order, want) {
			t.Errorf("split=%v: order %v, want %v", split, lay.Order, want)
		}
		if orderCount(g) != 1 || len(lay.Cls) != 6*nClasses || len(lay.Same) != 36 || lay.Cls[0] != 3 {
			t.Errorf("split=%v: %d requests, cls %d same %d", split, orderCount(g), len(lay.Cls), len(lay.Same))
		}
	}
}

// localReverse is a stand-in for the local order model that orders bottom to top, so a page it ordered shows.
func localReverse(calls *atomic.Int32) func(*Gray, []Line, []float32) ([]float32, []float32, []float32, error) {
	return func(_ *Gray, lines []Line, feats []float32) ([]float32, []float32, []float32, error) {
		calls.Add(1)
		n := len(lines)
		a, cls, same := make([]float32, n*n), make([]float32, n*nClasses), make([]float32, n*n)
		for i := 0; i < n; i++ {
			cls[i*nClasses] = 3
			for j := 0; j < n; j++ {
				a[i*n+j] = (feats[i*nFeats+1] - feats[j*nFeats+1]) * 100
				if i != j {
					same[i*n+j] = -5
				}
			}
		}
		return a, cls, same, nil
	}
}

// A page with more lines than the limit is ordered whole by the local model (a global order cannot be cut into
// chunks), and no request is sent.
func TestOrderOverLimitUsesLocalModelWhole(t *testing.T) {
	tops := []float64{300, 100, 500, 200, 400, 600, 50}
	var calls atomic.Int32
	g := newRig(t, rigOpts{orderLines: 4})
	g.m.orderLocal = localReverse(&calls)
	page, lines := orderPage(tops)
	lay, err := g.m.ReadingOrder(page, lines)
	if err != nil {
		t.Fatal(err)
	}
	if want := byTop(tops, true); !slices.Equal(lay.Order, want) {
		t.Errorf("order %v, want the local model's %v", lay.Order, want)
	}
	if orderCount(g) != 0 || calls.Load() != 1 {
		t.Errorf("%d order requests, %d local calls", orderCount(g), calls.Load())
	}
	// Within the limit the server orders (top to bottom).
	page, lines = orderPage(tops[:4])
	lay, err = g.m.ReadingOrder(page, lines)
	if err != nil || !slices.Equal(lay.Order, byTop(tops[:4], false)) || orderCount(g) != 1 || calls.Load() != 1 {
		t.Errorf("within the limit: %v, %v, %d requests, %d local calls", lay.Order, err, orderCount(g), calls.Load())
	}
}

// A server with a lower limit than the setting answers HTTP 400: that page goes to the local model, and the next
// page within the limit goes to the server again.
func TestOrderRefusedByServerUsesLocalModel(t *testing.T) {
	tops := []float64{300, 100, 500, 200, 400, 600}
	var calls atomic.Int32
	g := newRig(t, rigOpts{orderLines: 100, models: map[string]*oiptest.Model{"indra_order": orderModel(4, false)}})
	g.m.orderLocal = localReverse(&calls)
	page, lines := orderPage(tops)
	lay, err := g.m.ReadingOrder(page, lines)
	if err != nil {
		t.Fatal(err)
	}
	if want := byTop(tops, true); !slices.Equal(lay.Order, want) || orderCount(g) != 1 || calls.Load() != 1 {
		t.Errorf("order %v (want %v), %d requests, %d local calls", lay.Order, want, orderCount(g), calls.Load())
	}
	page, lines = orderPage(tops[:3])
	if lay, err = g.m.ReadingOrder(page, lines); err != nil || !slices.Equal(lay.Order, byTop(tops[:3], false)) {
		t.Errorf("small page: %v, %v", lay.Order, err)
	}
}

func TestOrderOverLimitWithoutLocalModelFails(t *testing.T) {
	g := newRig(t, rigOpts{orderLines: 2})
	g.m.dir = t.TempDir() // no order.onnx
	page, lines := orderPage([]float64{10, 100, 200})
	_, err := g.m.ReadingOrder(page, lines)
	if err == nil || !strings.Contains(err.Error(), "local order model is not available") || errors.Is(err, oip.ErrInferUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

// --- errors -----------------------------------------------------------------------------------------------------

func TestRemoteErrorClasses(t *testing.T) {
	page, lines := orderPage([]float64{10, 100})
	call := func(g *rig) error { _, err := g.m.ReadingOrder(page, lines); return err }

	t.Run("not ready", func(t *testing.T) {
		g := newRig(t, rigOpts{})
		g.srv.NotReady.Store(true)
		if err := call(g); !errors.Is(err, oip.ErrInferUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unauthorised", func(t *testing.T) {
		g := newRig(t, rigOpts{})
		g.srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(401)
			return true
		}
		err := call(g)
		if !errors.Is(err, oip.ErrInferUnavailable) || oip.Kind(err) != "credential refused" {
			t.Fatalf("err = %v (%q)", err, oip.Kind(err))
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		g := newRig(t, rigOpts{})
		g.probe(t)
		g.srv.Close()
		if err := call(g); !errors.Is(err, oip.ErrInferUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("model gone", func(t *testing.T) {
		g := newRig(t, rigOpts{})
		g.probe(t)
		g.srv.Unload("indra_order")
		if err := call(g); !errors.Is(err, oip.ErrInferUnavailable) || oip.Kind(err) != "model not found" {
			t.Fatalf("err = %v (%q)", err, oip.Kind(err))
		}
	})
	t.Run("model-not-found text does not fall back to the local model", func(t *testing.T) {
		var calls atomic.Int32
		g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_order": {
			Inputs: []oip.TensorMeta{tmeta("xs", 1, 1, -1, ordRow)}, Outputs: []oip.TensorMeta{tmeta("out", 1, -1, -1)},
			Infer: func(map[string]oip.Tensor) ([]oip.Tensor, error) {
				return nil, errors.New("model indra_order not found")
			}}}})
		g.m.orderLocal = localReverse(&calls)
		if err := call(g); !errors.Is(err, oip.ErrInferUnavailable) || calls.Load() != 0 {
			t.Fatalf("err = %v, local calls %d", err, calls.Load())
		}
	})
	t.Run("bad response fails the item only", func(t *testing.T) {
		var bad atomic.Bool
		bad.Store(true)
		chars := fakeVocab()
		g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_rec": recModel(chars, len(trEnTokens)+1, &bad)}})
		img := levelPage()
		box := []Box{{X0: 40, Y0: 60, X1: 600, Y1: 84}}
		_, err := g.m.Recognize(FromImage(img), box)
		if !errors.Is(err, oip.ErrBadResponse) || errors.Is(err, oip.ErrInferUnavailable) {
			t.Fatalf("err = %v", err)
		}
		bad.Store(false)
		got, err := g.m.Recognize(FromImage(img), box)
		if err != nil || got[0].Text != "aaş" {
			t.Fatalf("after the bad answer: %v, %+v", err, got)
		}
	})
}

// --- end to end -------------------------------------------------------------------------------------------------

// levelPage has three lines of 24 rows at y = 60, 160 and 260, drawn as vertical strokes (paper stays the median, so
// the line is not read as light on dark) whose grey level says which line they are.
func levelPage() image.Image {
	img := image.NewGray(image.Rect(0, 0, 640, 480))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	for k := 1; k <= 3; k++ {
		for y := 60 + (k-1)*100; y < 84+(k-1)*100; y++ {
			for x := 40; x < 600; x++ {
				if (x/4)%2 == 0 {
					img.Pix[y*img.Stride+x] = uint8(255 - 60*k)
				}
			}
		}
	}
	return img
}

func TestEndToEndSubsetAndFullVocabulary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nc      int
		classes string
	}{{"tr-en subset, auto", 0, ""}, {"tr-en subset, explicit", 0, "tr-en"}, {"full vocabulary, auto", len(fakeVocab()) + 1, "auto"}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t, rigOpts{nc: tc.nc, classes: tc.classes})
			g.probe(t)
			p := &Parser{m: g.m, NoDeskew: true}
			md, err := p.ParsePage(context.Background(), levelPage())
			if err != nil {
				t.Fatal(err)
			}
			a, b, c := strings.Index(md, "aaş"), strings.Index(md, "bbb"), strings.Index(md, "ccc")
			if a < 0 || b < a || c < b {
				t.Fatalf("markdown %q: want aaş, bbb, ccc in that order", md)
			}
			if orderCount(g) != 1 || g.srv.Count(http.MethodPost, "/indra_det/infer") != 1 || g.srv.Count(http.MethodPost, "/indra_rec/infer") != 3 {
				t.Errorf("requests: det %d rec %d order %d", g.srv.Count(http.MethodPost, "/indra_det/infer"), g.srv.Count(http.MethodPost, "/indra_rec/infer"), orderCount(g))
			}
		})
	}
}

func TestStatusListsIndraStages(t *testing.T) {
	g := newRig(t, rigOpts{stages: []string{"indra_det", "indra_order"}})
	g.probe(t)
	st := g.m.rem.r.Status()
	if st.Stages["indra_det"] != "remote" || st.Stages["indra_rec"] != "local" || st.Stages["indra_order"] != "remote" || len(st.Stages) != 3 {
		t.Fatalf("stages %v", st.Stages)
	}
}

// The real 1.2.0 vocabulary holds the subset's tokens in order, and the order model's thumbnails are the 12 x 48
// the packed row carries.
func TestRealVocabularyHoldsTheSubset(t *testing.T) {
	dir := os.Getenv(ModelDirEnv)
	if dir == "" || !Installed(dir) {
		t.Skipf("%s unset or the 1.2.0 models are not there", ModelDirEnv)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mt meta
	var v vocabJSON
	if err := json.Unmarshal(raw, &mt); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(mt.Vocab), &v); err != nil {
		t.Fatal(err)
	}
	keep, err := subsetKeep(v.Chars, trEnTokens)
	if err != nil || len(keep) != 347 || len(v.Chars)+1 != 1698 {
		t.Fatalf("subset %d classes of %d: %v", len(keep), len(v.Chars)+1, err)
	}
	if err := docparser.InitRuntime(); err != nil {
		t.Skipf("ONNX Runtime not available: %v", err)
	}
	ins, _, err := ort.GetInputOutputInfo(filepath.Join(dir, "order.onnx"))
	if err != nil {
		t.Fatal(err)
	}
	if h, w, err := thumbShape(ins); err != nil || h != ordTH || w != ordTW {
		t.Errorf("order thumbnails %dx%d (%v), the packed row carries %dx%d", h, w, err, ordTH, ordTW)
	}
}

// --- layouts and bucket sizes ---------------------------------------------------------------------------------

func TestValidateRecAndDetLayouts(t *testing.T) {
	x := &remoteIndra{classes: "auto", full: 1000, height: 96, trKeep: make([]int, 347)}
	ref, _ := oip.ParseModelRef("m")
	in := []oip.TensorMeta{tmeta("xs", 1, 1, 96, -1)}
	for _, tc := range []struct {
		name string
		out  oip.TensorMeta
		want string
	}{
		{"steps-major rank 3", tmeta("l", 1, -1, 347), ""},
		{"steps-major rank 4", tmeta("l", 1, 1, -1, 347), ""},
		{"class-major NCHW", tmeta("l", 1, 347, 1, -1), ""},
		{"class-major, classes variable", tmeta("l", 1, -1, 1, -1), ""},
		{"class-major wrong count", tmeta("l", 1, 123, 1, -1), "123 classes"},
		{"ambiguous", tmeta("l", 1, -1, -1, -1), "unambiguous"},
		{"ambiguous both fixed", tmeta("l", 1, 347, 347, 347), "unambiguous"},
		{"fully dynamic, classes last", tmeta("l", -1, -1, -1, 347), ""},
		{"fully dynamic, full vocabulary", tmeta("l", 1, -1, -1, 1000), ""},
		{"fully dynamic, not a class count", tmeta("l", 1, -1, -1, 123), "unambiguous"},
		{"variable axis 1 with a fixed last axis", tmeta("l", 1, -1, 1, 347), "unambiguous"},
	} {
		_, err := x.validateRec(ref, &oip.Metadata{Inputs: in, Outputs: []oip.TensorMeta{tc.out}})
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	_, err := x.validateDet(ref, &oip.Metadata{Inputs: []oip.TensorMeta{tmeta("x", 1, 1, -1, -1)}, Outputs: []oip.TensorMeta{tmeta("o", 1, 17, -1, -1)}})
	if err == nil || !strings.Contains(err.Error(), "16") {
		t.Errorf("a detector with 17 channels: %v", err)
	}
}

// The recogniser may answer [1,C,1,T] (NCHW) and with more steps than the crop has; the text, the token positions and
// the confidence are the same as for the plain form.
func TestRecognizerLayoutsAndExtraSteps(t *testing.T) {
	box := []Box{{X0: 40, Y0: 160, X1: 600, Y1: 184}}
	var base []Line
	for i, tc := range []struct {
		name  string
		cm    bool
		extra int
	}{{"plain", false, 0}, {"class-major", true, 0}, {"extra steps", false, 40}, {"class-major, extra steps", true, 40}} {
		chars := fakeVocab()
		g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_rec": recModelWith(chars, len(trEnTokens)+1, nil, tc.cm, tc.extra)}})
		got, err := g.m.Recognize(FromImage(levelPage()), box)
		if err != nil || got[0].Text != "bbb" {
			t.Fatalf("%s: %v %+v", tc.name, err, got)
		}
		if i == 0 {
			base = got
			continue
		}
		if len(got[0].Toks) != len(base[0].Toks) {
			t.Fatalf("%s: %d tokens, want %d", tc.name, len(got[0].Toks), len(base[0].Toks))
		}
		for k, tk := range got[0].Toks {
			// The step stride follows the steps read, so extra steps do not squeeze the positions.
			if math.Abs(tk.X-base[0].Toks[k].X) > 1e-6 || tk.ID != base[0].Toks[k].ID {
				t.Errorf("%s: token %d = %+v, want %+v", tc.name, k, tk, base[0].Toks[k])
			}
		}
	}
}

// A server that pads to a bucket answers with a bigger detector map and more order rows: the page is the corner.
func TestBucketSizedAnswers(t *testing.T) {
	for _, split := range []bool{false, true} {
		g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_det": detModelWith(96, 64), "indra_order": orderModelWith(0, split, 3)}})
		g.probe(t)
		p := &Parser{m: g.m, NoDeskew: true}
		md, err := p.ParsePage(context.Background(), levelPage())
		if err != nil {
			t.Fatalf("split=%v: %v", split, err)
		}
		a, b, c := strings.Index(md, "aaş"), strings.Index(md, "bbb"), strings.Index(md, "ccc")
		if a < 0 || b < a || c < b {
			t.Fatalf("split=%v: markdown %q", split, md)
		}
		tops := []float64{300, 100, 500, 200}
		page, lines := orderPage(tops)
		lay, err := g.m.ReadingOrder(page, lines)
		if err != nil || !slices.Equal(lay.Order, byTop(tops, false)) {
			t.Errorf("split=%v: order %v, %v", split, lay.Order, err)
		}
	}
}

// --- ONNX Runtime and the local stages, in fresh processes ------------------------------------------------------

// Opening a stage subset must not depend on anything else having started ONNX Runtime: each case runs in its own
// process. With all three stages remote an over-limit page is ordered by the real local model.
func TestOpenSubsetsInFreshProcess(t *testing.T) {
	dir := os.Getenv(ModelDirEnv)
	if dir == "" || !Installed(dir) {
		t.Skipf("%s unset or the 1.2.0 models are not there", ModelDirEnv)
	}
	if _, err := docparser.FindORTLibrary(); err != nil {
		t.Skipf("ONNX Runtime not found: %v", err)
	}
	for _, stages := range []string{"indra_det", "indra_det,indra_rec", "indra_det,indra_order", "indra_det,indra_rec,indra_order", "indra_rec,indra_order"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperOpenSubset$")
		cmd.Env = append(os.Environ(), "INDRA_HELPER_STAGES="+stages)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("stages %s: %v\n%s", stages, err, out)
		}
	}
}

func TestHelperOpenSubset(t *testing.T) {
	stages := os.Getenv("INDRA_HELPER_STAGES")
	if stages == "" {
		t.Skip("helper of TestOpenSubsetsInFreshProcess")
	}
	list := strings.Split(stages, ",")
	s := &docparser.InferSettings{URL: "http://127.0.0.1:1", Stages: list, Models: map[string]string{}, Timeout: time.Second, MaxInflight: 1,
		MaxResponseMB: 1, IndraClasses: "auto", IndraOrderLines: 2}
	m, err := OpenWith(os.Getenv(ModelDirEnv), 1, Options{Infer: s})
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	defer m.Close()
	if slices.Contains(list, "indra_order") {
		// Three lines are over the limit of two: the local model orders them, with no server reachable.
		page, lines := orderPage([]float64{300, 100, 200})
		lay, err := m.ReadingOrder(page, lines)
		if err != nil || len(lay.Order) != 3 {
			t.Fatalf("local fallback: %v, %v", lay, err)
		}
	}
}

// The class axis found at probe is kept: an answer in the other layout is a bad response, not a misread.
func TestRecognizerAnswerMustMatchTheDeclaredAxis(t *testing.T) {
	chars := fakeVocab()
	nc := len(trEnTokens) + 1
	// Declared fully dynamic with the classes last, served as steps-major: works (R1).
	m := recModelWith(chars, nc, nil, false, 0)
	m.Outputs = []oip.TensorMeta{tmeta("logits", -1, -1, -1, int64(nc))}
	g := newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_rec": m}})
	g.probe(t)
	box := []Box{{X0: 40, Y0: 160, X1: 600, Y1: 184}}
	if got, err := g.m.Recognize(FromImage(levelPage()), box); err != nil || got[0].Text != "bbb" {
		t.Fatalf("dynamic declaration: %v %+v", err, got)
	}
	// Declared class-major, answered steps-major: refused.
	cm := recModelWith(chars, nc, nil, false, 0)
	cm.Outputs = []oip.TensorMeta{tmeta("logits", 1, int64(nc), 1, -1)}
	g = newRig(t, rigOpts{models: map[string]*oiptest.Model{"indra_rec": cm}})
	g.probe(t)
	_, err := g.m.Recognize(FromImage(levelPage()), box)
	if !errors.Is(err, oip.ErrBadResponse) || !strings.Contains(err.Error(), "declared its classes") {
		t.Fatalf("a layout other than the declared one: %v", err)
	}
}
