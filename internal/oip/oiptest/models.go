package oiptest

import (
	"fmt"
	"strings"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// Geometry the page parser expects of the models it serves (PicoDet layout
// and the PP-OCR detector and Latin recogniser).
const (
	LayoutH, LayoutW = 800, 608
	RecClasses       = 504 // 502 dictionary lines + blank + space
	DetOut           = "fetch_name_0"
	RecOut           = "fetch_name_0"
)

// LayoutOutputs are the eight output names of the layout model.
var LayoutOutputs = []string{
	"transpose_0.tmp_0", "transpose_2.tmp_0", "transpose_4.tmp_0", "transpose_6.tmp_0",
	"transpose_1.tmp_0", "transpose_3.tmp_0", "transpose_5.tmp_0", "transpose_7.tmp_0",
}

func meta(name string, shape ...int64) oip.TensorMeta {
	return oip.TensorMeta{Name: name, Datatype: "FP32", Shape: shape}
}

// LayoutMeta, DetMeta and RecMeta are the metadata a correct server declares.
func LayoutMeta() (in, out []oip.TensorMeta) {
	in = []oip.TensorMeta{meta("image", 1, 3, LayoutH, LayoutW)}
	cells := []int64{7600, 1900, 475, 130}
	for i := 0; i < 4; i++ {
		out = append(out, meta(LayoutOutputs[i], 1, cells[i], 5))
	}
	for i := 0; i < 4; i++ {
		out = append(out, meta(LayoutOutputs[4+i], 1, cells[i], 32))
	}
	return in, out
}

func DetMeta() (in, out []oip.TensorMeta) {
	return []oip.TensorMeta{meta("x", -1, 3, -1, -1)}, []oip.TensorMeta{meta(DetOut, -1, 1, -1, -1)}
}

func RecMeta() (in, out []oip.TensorMeta) {
	return []oip.TensorMeta{meta("x", -1, 3, 48, -1)}, []oip.TensorMeta{meta(RecOut, -1, -1, RecClasses)}
}

// LayoutModel finds one text block: a box centred on the cell (row 20, col
// 20) of the coarsest level, 384 px wide and high in model pixels.
func LayoutModel() *Model {
	in, out := LayoutMeta()
	return &Model{Inputs: in, Outputs: out, Infer: func(map[string]oip.Tensor) ([]oip.Tensor, error) {
		cells := []int{7600, 1900, 475, 130}
		res := make([]oip.Tensor, 8)
		for i := 0; i < 4; i++ {
			res[i] = oip.Tensor{Name: LayoutOutputs[i], Shape: []int{1, cells[i], 5}, Data: make([]float32, cells[i]*5)}
			res[4+i] = oip.Tensor{Name: LayoutOutputs[4+i], Shape: []int{1, cells[i], 32}, Data: make([]float32, cells[i]*32)}
		}
		// Level 3: stride 64, 10 columns; cell (row 6, col 4), class text (0), distances 3 strides.
		const idx = 6*10 + 4
		res[3].Data[idx*5+0] = 0.9
		reg := res[7].Data[idx*32:]
		for side := 0; side < 4; side++ {
			for b := 0; b < 8; b++ {
				reg[side*8+b] = -20
			}
			reg[side*8+3] = 20
		}
		return res, nil
	}}
}

// DetModel answers with a probability map that is 0.9 inside one rectangle
// (rows 40-43 % of the height, columns 10-70 % of the width) and 0 elsewhere.
func DetModel() *Model {
	in, out := DetMeta()
	return &Model{Inputs: in, Outputs: out, Infer: func(m map[string]oip.Tensor) ([]oip.Tensor, error) {
		x, ok := m["x"]
		if !ok || len(x.Shape) != 4 {
			return nil, fmt.Errorf("want input x [N,3,H,W]")
		}
		h, w := x.Shape[2], x.Shape[3]
		p := make([]float32, h*w)
		for y := h * 40 / 100; y < h*43/100; y++ {
			for xx := w * 10 / 100; xx < w*70/100; xx++ {
				p[y*w+xx] = 0.9
			}
		}
		return []oip.Tensor{{Name: DetOut, Shape: []int{1, 1, h, w}, Data: p}}, nil
	}}
}

// dictRunes are the characters of TestDictionary, in class order starting at class 1.
const dictRunes = " abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.,:;-ıİşŞğĞçÇöÖüÜ"

// Text is the fixed line the recogniser spells.
const Text = "ışığa İzmir şoğ"

// TestDictionary returns the 502 character lines of a stand-in Latin
// dictionary (the plugin adds the CTC blank and the trailing space).
func TestDictionary() string {
	lines := make([]string, 0, 502)
	for _, r := range dictRunes {
		lines = append(lines, string(r))
	}
	for r := rune(0xE000); len(lines) < 502; r++ {
		lines = append(lines, string(r))
	}
	return strings.Join(lines, "\n")
}

// classOf returns the CTC class of a rune of Text: line k of the dictionary is class k+1.
func classOf(r rune) int {
	for i, d := range []rune(dictRunes) {
		if d == r {
			return i + 1
		}
	}
	return 0
}

// RecModel spells Text: one character every second step, blanks between, with
// probability 0.99. A line too short for it spells a prefix.
func RecModel() *Model {
	in, out := RecMeta()
	return &Model{Inputs: in, Outputs: out, Infer: func(m map[string]oip.Tensor) ([]oip.Tensor, error) {
		x, ok := m["x"]
		if !ok || len(x.Shape) != 4 {
			return nil, fmt.Errorf("want input x [N,3,48,W]")
		}
		n, w := x.Shape[0], x.Shape[3]
		steps := w / 8
		data := make([]float32, n*steps*RecClasses)
		for b := 0; b < n; b++ {
			runes := []rune(Text)
			for t := 0; t < steps; t++ {
				row := data[(b*steps+t)*RecClasses : (b*steps+t+1)*RecClasses]
				class := 0
				if t%2 == 1 && t/2 < len(runes) {
					class = classOf(runes[t/2])
				}
				row[class] = 0.99
			}
		}
		return []oip.Tensor{{Name: RecOut, Shape: []int{n, steps, RecClasses}, Data: data}}, nil
	}}
}

// Models returns the three models under the default names.
func Models() map[string]*Model {
	return map[string]*Model{
		"layout_publaynet":   LayoutModel(),
		"ppocrv5_mobile_det": DetModel(),
		"ppocrv5_latin_rec":  RecModel(),
	}
}
