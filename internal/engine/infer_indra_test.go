package engine

import (
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// The Indra engine reads only the Indra stages of the list; without an address, or with PP-OCR stages only, it
// runs locally as before, and a broken value is an error (the parser stays off, no fallback).
func TestIndraOptionsFromEnv(t *testing.T) {
	set := func(url, stages string) {
		t.Setenv(docparser.InferURLEnv, url)
		t.Setenv(docparser.InferStagesEnv, stages)
		t.Setenv(docparser.InferTokenEnv, "")
		t.Setenv(docparser.InferTokenFileEnv, "")
	}
	set("", "indra_det")
	if opt, remote, err := indraOptions(); err != nil || remote || opt.Infer != nil {
		t.Errorf("no address: %v %v %v", opt, remote, err)
	}
	set("http://127.0.0.1:9", "")
	if _, remote, err := indraOptions(); err != nil || remote {
		t.Errorf("default stages: %v %v", remote, err)
	}
	set("http://127.0.0.1:9", "det,rec")
	if _, remote, err := indraOptions(); err != nil || remote {
		t.Errorf("PP-OCR stages only: %v %v", remote, err)
	}
	set("http://127.0.0.1:9", "layout,indra_rec,indra_order")
	t.Setenv(docparser.InferIndraClassesEnv, "tr-en")
	opt, remote, err := indraOptions()
	if err != nil || !remote || opt.Infer == nil || opt.Infer.IndraClasses != "tr-en" || opt.Infer.IndraOrderLines != docparser.DefaultIndraOrderLines {
		t.Fatalf("indra stages: %+v %v %v", opt.Infer, remote, err)
	}
	if pp, ind := docparser.SplitStages(opt.Infer.Stages); len(pp) != 1 || len(ind) != 2 {
		t.Errorf("split %v %v", pp, ind)
	}
	t.Setenv(docparser.InferIndraClassesEnv, "klingon")
	if _, _, err := indraOptions(); err == nil || !strings.Contains(err.Error(), "tr-en") {
		t.Errorf("a bad class setting: %v", err)
	}
}
