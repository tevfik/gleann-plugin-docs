package indra

import (
	"strings"
	"testing"

	ort "github.com/yalue/onnxruntime_go"
)

func TestCheckRecOutputs(t *testing.T) {
	old := []ort.InputOutputInfo{{Name: "ids", Dimensions: ort.NewShape(-1, -1)}, {Name: "conf", Dimensions: ort.NewShape(-1, -1)}, {Name: "lengths", Dimensions: ort.NewShape(-1)}}
	err := checkRecOutputs(old)
	if err == nil || !strings.Contains(err.Error(), "models download --indra") {
		t.Fatalf("a pre-1.2.0 recogniser must fail with the download hint, got %v", err)
	}
	cur := []ort.InputOutputInfo{{Name: "lengths", Dimensions: ort.NewShape(-1)}, {Name: "logits", Dimensions: ort.NewShape(-1, -1, 245)}}
	if err := checkRecOutputs(cur); err != nil {
		t.Fatal(err)
	}
	if checkRecOutputs([]ort.InputOutputInfo{{Name: "logits", Dimensions: ort.NewShape(-1, 245)}}) == nil {
		t.Error("logits must have 3 dimensions")
	}
}

func TestThumbShape(t *testing.T) {
	in := func(d ...int64) []ort.InputOutputInfo {
		return []ort.InputOutputInfo{{Name: "feats"}, {Name: "thumbs", Dimensions: ort.NewShape(d...)}}
	}
	if h, w, err := thumbShape(in(-1, -1, 1, 12, 48)); err != nil || h != 12 || w != 48 {
		t.Fatalf("%d x %d, %v", h, w, err)
	}
	for _, d := range [][]int64{{-1, -1, 3, 12, 48}, {-1, -1, 1, -1, 48}, {-1, 12, 48}} {
		if _, _, err := thumbShape(in(d...)); err == nil {
			t.Errorf("dimensions %v accepted", d)
		}
	}
	_, _, err := thumbShape([]ort.InputOutputInfo{{Name: "feats"}, {Name: "mask"}})
	if err == nil || !strings.Contains(err.Error(), "models download --indra") {
		t.Errorf("an order model without thumbs: %v", err)
	}
}
