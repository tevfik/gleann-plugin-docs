package indra

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// misconfigurations of the server, and the kind the logs and /health name them by
var outageKinds = []struct{ fault, kind string }{
	{"unauthorized", "unauthorized"},
	{"redirect", "redirect"},
	{"model_missing", "model_missing"},
	{"model_mismatch", "model_mismatch"},
}

func stageLines(logs string) (n int) {
	return strings.Count(logs, "[infer]")
}

// With infer_fallback=error every kind of outage fails the page with an ErrInferUnavailable (a 503 in the
// engine): none of them reads on the CPU.
func TestErrorModeFailsForEveryKindOfOutage(t *testing.T) {
	for _, k := range outageKinds {
		t.Run(k.fault, func(t *testing.T) {
			g := newRig(t, rigOpts{fallback: docparser.FallbackError})
			localStages(t, g) // present, and never used
			p := &Parser{m: g.m, NoDeskew: true}
			logs := logsTo(t)
			g.srv.SetFault(k.fault)
			_ = g.m.rem.r.Probe(context.Background())
			for page := 1; page <= 2; page++ {
				md, err := p.ParsePage(context.Background(), levelPage())
				if !errors.Is(err, oip.ErrInferUnavailable) || md != "" {
					t.Fatalf("page %d: md = %q, err = %v; want ErrInferUnavailable", page, md, err)
				}
				if got := docparser.KindName(oip.Kind(err)); got != k.kind {
					t.Errorf("page %d: kind = %q, want %q (%v)", page, got, k.kind, err)
				}
			}
			if stageLines(logs.String()) != 0 {
				t.Errorf("error mode logged a fallback")
			}
		})
	}
}

// With infer_fallback=local every kind of outage reads on the local models, and the state change is logged once
// per stage: not once per page, again only when the kind changes, and once when the remote is back.
func TestFallbackLogsOnStateChangeOnly(t *testing.T) {
	g := newRig(t, rigOpts{fallback: docparser.FallbackLocal})
	localStages(t, g)
	g.probe(t)
	p := &Parser{m: g.m, NoDeskew: true}
	want, err := p.ParsePage(context.Background(), levelPage())
	if err != nil {
		t.Fatal(err)
	}
	logs := logsTo(t)
	pages := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			got, err := p.ParsePage(context.Background(), levelPage())
			if err != nil || got != want {
				t.Fatalf("%q, %v; want %q", got, err, want)
			}
		}
	}
	prev := ""
	for _, k := range outageKinds {
		g.srv.SetFault(k.fault)
		_ = g.m.rem.r.Probe(context.Background())
		before := stageLines(logs.String())
		pages(5)
		first := stageLines(logs.String()) - before
		if first < 1 || first > 3 {
			t.Fatalf("%s: %d log lines for five pages, want one per stage that ran (at most 3):\n%s", k.fault, first, logs)
		}
		if !strings.Contains(logs.String(), k.kind) {
			t.Errorf("%s: the log does not name the kind %q:\n%s", k.fault, k.kind, logs)
		}
		if prev != "" && !strings.Contains(logs.String(), "now "+k.kind+" (was "+prev+")") {
			t.Errorf("%s: no line for the change from %s:\n%s", k.fault, prev, logs)
		}
		mark := stageLines(logs.String())
		pages(5) // same state: silence
		if after := stageLines(logs.String()); after != mark {
			t.Fatalf("%s: %d more log lines while nothing changed:\n%s", k.fault, after-mark, logs)
		}
		prev = k.kind
	}
	g.srv.SetFault("")
	before := stageLines(logs.String())
	if err := g.m.rem.r.Probe(context.Background()); err != nil { // the probe that closes the circuit says every stage is back
		t.Fatal(err)
	}
	pages(5)
	if got := strings.Count(logs.String(), "is back"); got < 1 || got > 3 || stageLines(logs.String())-before != got {
		t.Fatalf("%d recovery lines:\n%s", got, logs)
	}
	mark := stageLines(logs.String())
	pages(5)
	if stageLines(logs.String()) != mark {
		t.Errorf("logged again while the remote stays up:\n%s", logs)
	}
}

// When the server comes back, the first conversion after it uses it for every stage, and each stage says it is back:
// the circuit was kept open for 5 s after the last failure, so the first stage calls still ran locally and a later one
// (after the time passed) closed it, leaving the first stages local while the status already read remote.
func TestFirstConversionAfterRecoveryRunsEveryStageRemotely(t *testing.T) {
	g := newRig(t, rigOpts{fallback: docparser.FallbackLocal})
	localStages(t, g)
	g.probe(t)
	p := &Parser{m: g.m, NoDeskew: true}
	convert := func(pages int) string {
		t.Helper()
		ctx := docparser.WithConversation(context.Background()) // one conversion
		var last string
		for i := 0; i < pages; i++ {
			md, err := p.ParsePage(ctx, levelPage())
			if err != nil {
				t.Fatal(err)
			}
			last = md
		}
		return last
	}
	want := convert(1) // on the server
	var local [3]atomic.Int32
	det, rec, ord := g.m.detLocal, g.m.recLocal, g.m.orderLocal
	g.m.detLocal = func(a []float32, h, w int) ([]float32, int, int, int, error) { local[0].Add(1); return det(a, h, w) }
	g.m.recLocal = func(a []float32, h, w int) ([]float32, int, int, []int, error) { local[1].Add(1); return rec(a, h, w) }
	g.m.orderLocal = func(pg *Gray, l []Line, f []float32) ([]float32, []float32, []float32, error) {
		local[2].Add(1)
		return ord(pg, l, f)
	}
	logs := logsTo(t)

	g.srv.SetFault("unauthorized")
	if got := convert(2); got != want {
		t.Fatalf("on the local models: %q, want %q", got, want)
	}
	if local[0].Load() == 0 || local[1].Load() == 0 || local[2].Load() == 0 {
		t.Fatalf("local calls det/rec/order = %d/%d/%d during the outage", local[0].Load(), local[1].Load(), local[2].Load())
	}
	if st := g.m.rem.r.Status(); st.Ready {
		t.Fatalf("the remote reads ready during the outage")
	}

	// Back. The status does not claim the remote before a probe has found it, and the first conversion probes.
	g.srv.SetFault("")
	before := [3]int{g.srv.Count(http.MethodPost, "/indra_det/infer"), g.srv.Count(http.MethodPost, "/indra_rec/infer"), g.srv.Count(http.MethodPost, "/indra_order/infer")}
	localBefore := [3]int32{local[0].Load(), local[1].Load(), local[2].Load()}
	if got := convert(2); got != want {
		t.Fatalf("after recovery: %q, want %q", got, want)
	}
	for i, name := range []string{"det", "rec", "order"} {
		if n := g.srv.Count(http.MethodPost, "/indra_"+name+"/infer") - before[i]; n == 0 {
			t.Errorf("indra %s did not run on the server in the first conversion after recovery", name)
		}
		if n := local[i].Load() - localBefore[i]; n != 0 {
			t.Errorf("indra %s ran %d times locally in the first conversion after recovery", name, n)
		}
	}
	if st := g.m.rem.r.Status(); !st.Ready {
		t.Errorf("the remote does not read ready after recovery")
	}
	for _, stage := range []string{"indra det", "indra rec", "indra order"} {
		if n := strings.Count(logs.String(), "remote "+stage+" is back"); n != 1 {
			t.Errorf("%q is back: %d lines, want 1:\n%s", stage, n, logs)
		}
	}
}

// The server swaps what a model name serves while the plugin runs and stays ready: the call that meets it is an
// outage of kind model_mismatch (the status says so, once in the log), the page is read locally in local mode or
// fails with an ErrInferUnavailable in error mode, and the next probe finds the model again.
func TestModelSwappedMidRunIsAMismatchOutage(t *testing.T) {
	swapped := func() *oiptest.Model {
		m := detModel()
		m.Inputs = []oip.TensorMeta{tmeta("other", 1, 3, 64, 64)}
		m.Infer = func(map[string]oip.Tensor) ([]oip.Tensor, error) { return nil, errors.New("another model now") }
		return m
	}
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
			logs := logsTo(t)
			g.srv.SetModel("indra_det", swapped())

			got, err := p.ParsePage(context.Background(), levelPage())
			if mode == docparser.FallbackError {
				if !errors.Is(err, oip.ErrInferUnavailable) || oip.Kind(err) != "model mismatch" || got != "" {
					t.Fatalf("got %q, %v; want a model mismatch outage", got, err)
				}
			} else {
				if err != nil || got != want {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
				// One line per stage, however many pages.
				for _, stage := range []string{"indra det", "indra rec", "indra order"} {
					if n := strings.Count(logs.String(), "remote "+stage+" is unavailable (model_mismatch"); n != 1 {
						t.Errorf("%s: %d log lines naming the mismatch, want 1:\n%s", stage, n, logs)
					}
				}
			}
			st := g.m.rem.r.Status()
			if st.Ready || st.Reason != "model mismatch" {
				t.Fatalf("status = %+v, want not ready with the reason model mismatch", st)
			}

			// The model is back; the next probe recovers and the remote is used again.
			g.srv.SetModel("indra_det", detModel())
			g.probe(t)
			before := g.srv.Count(http.MethodPost, "/indra_det/infer")
			if got, err := p.ParsePage(context.Background(), levelPage()); err != nil || got != want {
				t.Fatalf("after recovery: %q, %v", got, err)
			}
			if g.srv.Count(http.MethodPost, "/indra_det/infer") == before {
				t.Errorf("the detector did not run on the server after recovery")
			}
		})
	}
}
