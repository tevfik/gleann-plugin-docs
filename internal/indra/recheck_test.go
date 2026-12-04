package indra

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// An overloaded server: the ready check and the metadata answer 200, every /infer answers 503. A conversation of
// several pages must not probe for each of them, nor log "unavailable" and "is back" for each: one immediate probe
// per conversation, then the normal 5 s rule.
func TestOverloadedServerCostsOneProbePerConversation(t *testing.T) {
	chars := fakeVocab()
	nc := len(trEnTokens) + 1
	back := oiptest.New(t, map[string]*oiptest.Model{"indra_det": detModel(), "indra_rec": recModel(chars, nc, nil), "indra_order": orderModel(0, false)})
	u, _ := url.Parse(back.URL)
	rp := httputil.NewSingleHostReverseProxy(u)
	var overloaded atomic.Bool
	var ready atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/health/ready") {
			ready.Add(1)
		}
		if overloaded.Load() && strings.HasSuffix(r.URL.Path, "/infer") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	s := &docparser.InferSettings{URL: front.URL, Stages: docparser.IndraStages, Models: map[string]string{}, Timeout: 2 * time.Second, MaxInflight: 1,
		MaxResponseMB: 64, Fallback: docparser.FallbackLocal}
	m := &Model{chars: chars, window: 3, longSide: 640}
	var err error
	if m.rem, err = newRemoteIndra(m, s, docparser.IndraStages); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	g := &rig{srv: back, m: m, chars: chars}
	localStages(t, g)
	g.probe(t)
	p := &Parser{m: m, NoDeskew: true}
	want, err := p.ParsePage(context.Background(), levelPage())
	if err != nil {
		t.Fatal(err)
	}
	logs := logsTo(t)
	overloaded.Store(true)
	probes := ready.Load()
	ctx := docparser.WithConversation(context.Background())
	for i := 0; i < 5; i++ {
		if got, err := p.ParsePage(ctx, levelPage()); err != nil || got != want {
			t.Fatalf("page %d: %q, %v", i, got, err)
		}
	}
	if n := ready.Load() - probes; n > 1 {
		t.Errorf("%d probes for one conversation of 5 pages, want at most 1", n)
	}
	// A passed probe followed by a failing call is no recovery: no "is back" until a call succeeds, and no repeat of
	// the "unavailable" line of a stage whose state did not change.
	if n := strings.Count(logs.String(), "is back"); n != 0 {
		t.Errorf("%d \"is back\" lines while no call succeeded:\n%s", n, logs)
	}
	for _, stage := range []string{"indra det", "indra rec", "indra order"} {
		if n := strings.Count(logs.String(), "remote "+stage+" is unavailable"); n > 1 {
			t.Errorf("%s: %d \"unavailable\" lines, want at most 1:\n%s", stage, n, logs)
		}
	}
	// It is back: the next conversation uses it and the stages say so once.
	overloaded.Store(false)
	for i := 0; i < 2; i++ {
		if got, err := p.ParsePage(docparser.WithConversation(context.Background()), levelPage()); err != nil || got != want {
			t.Fatalf("after the overload: %q, %v", got, err)
		}
	}
	for _, stage := range []string{"indra det", "indra rec", "indra order"} {
		if n := strings.Count(logs.String(), "remote "+stage+" is back"); n != 1 {
			t.Errorf("%s: %d \"is back\" lines after the recovery, want 1:\n%s", stage, n, logs)
		}
	}
}

// A model swapped for one with the same tensor names but another shape answers 200: the callers' own shape check
// finds it. The metadata is probed again (it is not what the plugin probed), the stage is an outage of kind
// model_mismatch (local model in local mode, 503 in error mode) and /health reads degraded, not ready.
func TestSwapWithTheSameNamesAndAnotherShapeIsAMismatchOutage(t *testing.T) {
	swapped := &oiptest.Model{
		Inputs: []oip.TensorMeta{tmeta("x", 1, 1, -1, -1)}, Outputs: []oip.TensorMeta{tmeta("out", 1, 2, -1, -1)},
		Infer: func(in map[string]oip.Tensor) ([]oip.Tensor, error) {
			x := in["x"]
			oh, ow := x.Shape[2]/2, x.Shape[3]/2
			return []oip.Tensor{{Name: "out", Shape: []int{1, 2, oh, ow}, Data: make([]float32, 2*oh*ow)}}, nil
		}}
	for _, mode := range []string{docparser.FallbackLocal, docparser.FallbackError} {
		t.Run(mode, func(t *testing.T) {
			g := newRig(t, rigOpts{fallback: mode})
			localStages(t, g)
			g.probe(t)
			p := &Parser{m: g.m, NoDeskew: true}
			want, err := p.ParsePage(context.Background(), levelPage())
			if err != nil {
				t.Fatal(err)
			}
			g.srv.SetModel("indra_det", swapped)
			got, err := p.ParsePage(docparser.WithConversation(context.Background()), levelPage())
			if mode == docparser.FallbackError {
				if !errors.Is(err, oip.ErrInferUnavailable) || oip.Kind(err) != "model mismatch" || got != "" {
					t.Fatalf("got %q, %v; want a model mismatch outage", got, err)
				}
			} else if err != nil || got != want {
				t.Fatalf("got %q, %v; want %q read on the local models", got, err, want)
			}
			if st := g.m.rem.r.Status(); st.Ready || st.Reason != "model mismatch" {
				t.Fatalf("status = %+v, want not ready with the reason model mismatch", st)
			}
		})
	}
}

// A page that waited for Close gets a clean error, not one from a destroyed session.
func TestPageAfterCloseIsACleanError(t *testing.T) {
	g := newRig(t, rigOpts{})
	p := &Parser{m: g.m, NoDeskew: true}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ParsePage(context.Background(), levelPage()); !errors.Is(err, errParserClosed) {
		t.Errorf("ParsePage: %v", err)
	}
	if _, err := p.TableBoxes(context.Background(), image.NewGray(image.Rect(0, 0, 64, 64))); !errors.Is(err, errParserClosed) {
		t.Errorf("TableBoxes: %v", err)
	}
}

// The recogniser is swapped for one with another class count and the same names while several lines of a page are
// read at once: the first failing line starts the recheck and cancels its siblings, and the recheck must still finish
// and find the swap, whichever call fails first. Local mode reads the page on the local models, error mode fails it
// as a model mismatch outage; either way the circuit opens.
func TestConcurrentRecSwapIsAMismatchOutage(t *testing.T) {
	const other = 57
	swapped := &oiptest.Model{
		Inputs: []oip.TensorMeta{tmeta("xs", 1, 1, 96, -1)}, Outputs: []oip.TensorMeta{tmeta("logits", 1, -1, other)},
		Infer: func(in map[string]oip.Tensor) ([]oip.Tensor, error) {
			steps := (in["xs"].Shape[3] + 3) / 4
			return []oip.Tensor{{Name: "logits", Shape: []int{1, steps, other}, Data: make([]float32, steps*other)}}, nil
		}}
	for _, inflight := range []int{1, 4} {
		for _, mode := range []string{docparser.FallbackLocal, docparser.FallbackError} {
			t.Run(fmt.Sprintf("%s-%d", mode, inflight), func(t *testing.T) {
				g := newRig(t, rigOpts{fallback: mode, inflight: inflight})
				localStages(t, g)
				g.probe(t)
				p := &Parser{m: g.m, NoDeskew: true}
				want, err := p.ParsePage(context.Background(), levelPage())
				if err != nil {
					t.Fatal(err)
				}
				g.srv.SetModel("indra_rec", swapped)
				got, err := p.ParsePage(docparser.WithConversation(context.Background()), levelPage())
				if mode == docparser.FallbackError {
					if !errors.Is(err, oip.ErrInferUnavailable) || oip.Kind(err) != "model mismatch" || got != "" {
						t.Fatalf("got %q, %v; want a model mismatch outage", got, err)
					}
				} else if err != nil || got != want {
					t.Fatalf("got %q, %v; want %q read on the local models", got, err, want)
				}
				if st := g.m.rem.r.Status(); st.Ready || st.Reason != "model mismatch" {
					t.Fatalf("status = %+v, want not ready with the reason model mismatch", st)
				}
			})
		}
	}
}
