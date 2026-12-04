package indra

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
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
	if err := g.m.rem.r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := stageLines(logs.String())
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
