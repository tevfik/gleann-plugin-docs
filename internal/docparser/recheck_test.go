package docparser

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// A recogniser swapped for one with another dictionary keeps its tensor names and answers 200: the plugin's own class
// count check finds it. The metadata is probed again, and the stage is an outage of kind model_mismatch (the local
// model in local mode, 503 in error mode), not a malformed answer of every page.
func TestSwappedRecogniserDictionaryIsAMismatchOutage(t *testing.T) {
	const classes = 600
	in, _ := oiptest.RecMeta()
	swapped := &oiptest.Model{
		Inputs:  in,
		Outputs: []oip.TensorMeta{{Name: oiptest.RecOut, Datatype: "FP32", Shape: []int64{-1, -1, classes}}},
		Infer: func(m map[string]oip.Tensor) ([]oip.Tensor, error) {
			x := m["x"]
			n, steps := x.Shape[0], x.Shape[3]/8
			return []oip.Tensor{{Name: oiptest.RecOut, Shape: []int{n, steps, classes}, Data: make([]float32, n*steps*classes)}}, nil
		}}
	srv := oiptest.New(t, oiptest.Models())
	p := fbParser(t, srv.URL, writeDict(t), FallbackLocal)
	r := p.Remote()
	if err := r.Probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	rec := &remoteRec{r: r}
	call := func() error {
		_, _, _, err := rec.Run(context.Background(), make([]float32, 3*recHeight*64), 1, 64)
		return err
	}
	if err := call(); err != nil {
		t.Fatalf("before the swap: %v", err)
	}
	srv.SetModel("ppocrv5_latin_rec", swapped)
	err := call()
	if !errors.Is(err, oip.ErrInferUnavailable) || oip.Kind(err) != "model mismatch" {
		t.Fatalf("after the swap: %v, want an outage of kind model mismatch", err)
	}
	if st := r.Status(); st.Ready || st.Reason != "model mismatch" {
		t.Errorf("status = %+v", st)
	}
	// Back: the next probe recovers.
	srv.SetModel("ppocrv5_latin_rec", oiptest.RecModel())
	if err := r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := call(); err != nil {
		t.Errorf("after the model is back: %v", err)
	}
}

// A server that refuses calls on purpose (HTTP 400, say a page over its order limit) or a model that answers badly now
// and then does not cost a metadata probe per call: a recheck that found nothing wrong is not repeated within 5 s.
func TestBenignRefusalsDoNotProbeForEveryCall(t *testing.T) {
	srv := oiptest.New(t, oiptest.Models())
	p := fbParser(t, srv.URL, writeDict(t), FallbackError)
	r := p.Remote()
	if err := r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	bad := oiptest.DetModel()
	bad.Infer = func(map[string]oip.Tensor) ([]oip.Tensor, error) { return nil, errors.New("page over the limit") }
	srv.SetModel("ppocrv5_mobile_det", bad)
	det := &remoteDet{r: r}
	for i := 0; i < 6; i++ {
		_, _, _, err := det.Run(context.Background(), make([]float32, 3*32*32), 32, 32)
		var se *oip.StatusError
		if !errors.As(err, &se) || errors.Is(err, oip.ErrInferUnavailable) {
			t.Fatalf("call %d: %v, want the refusal as it is", i, err)
		}
	}
	probes := 0
	for _, r := range srv.Requests() {
		if strings.HasSuffix(r.Path, "/health/ready") {
			probes++
		}
	}
	// One probe at startup (the explicit Probe above) and at most one recheck in 6 calls.
	if probes > 2 {
		t.Errorf("%d readiness probes for 6 refused calls, want the startup one and at most one recheck", probes)
	}
	// 5 s later the model is checked again.
	r.now = func() time.Time { return time.Now().Add(6 * time.Second) }
	if _, _, _, err := det.Run(context.Background(), make([]float32, 3*32*32), 32, 32); err == nil {
		t.Fatal("the refusal vanished")
	}
	n := 0
	for _, q := range srv.Requests() {
		if strings.HasSuffix(q.Path, "/health/ready") {
			n++
		}
	}
	if n != probes+1 {
		t.Errorf("%d probes after the 5 s window, want %d", n, probes+1)
	}
}
