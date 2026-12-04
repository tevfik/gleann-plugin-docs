package indra

import (
	"context"
	"fmt"
	"math"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

const (
	recBatch     = 64
	recMaxRatio  = 1.3
	recMinWidth  = 64
	recMaxArea   = 64 * 640
	minConf      = 0.5
	recWidthStep = widthMultiple
)

// Tok is one recognised character: its class id and the page x of its CTC peak.
type Tok struct {
	ID int64
	X  float64
}

// Line is one recognised text line.
type Line struct {
	Box  Box
	Text string
	Conf float64
	Toks []Tok
}

// Recognize reads the lines with the Latin recogniser. A line under minConf
// keeps its box and gets no text (empty fields, rules, checkboxes).
func (m *Model) Recognize(g *Gray, boxes []Box) ([]Line, error) {
	lines := make([]Line, len(boxes))
	crops := make([][]float32, len(boxes))
	widths := make([]int, len(boxes))
	single := make([]int, len(boxes)) // width of the one-row crop: batching and x mapping use it
	var height int
	for i, b := range boxes {
		lines[i].Box = b
		crops[i], widths[i], height = cropLine(g, b, m.window, isDarkLine(g, b))
		_, _, _, _, single[i], _ = cropGeometry(b, 1)
	}
	var fellBack error // the outage that sent this page to the local recogniser
	if m.rem.has(docparser.StageIndraRec) {
		err := m.recognizeRemote(lines, crops, widths, single, height)
		if err == nil {
			m.rem.r.NoteStage(docparser.StageIndraRec, nil)
			return lines, nil
		}
		if !m.rem.r.UsesLocalFallback(m.callCtx(), err) {
			return nil, err
		}
		// The server is unavailable: the local recogniser reads the whole page, not only the lines the server did
		// not answer, so that no page mixes two readings.
		if lerr := m.ensureLocalRec(); lerr != nil {
			return nil, docparser.FallbackFailed("indra rec", err, lerr)
		}
		m.rem.r.NoteStage(docparser.StageIndraRec, err)
		for i, b := range boxes {
			lines[i] = Line{Box: b}
		}
		fellBack = err
	}
	wrap := func(err error) error {
		if fellBack != nil {
			return docparser.FallbackRunFailed("indra rec", fellBack, err)
		}
		return err
	}
	if m.recLocal != nil {
		local := func(_ context.Context, crop []float32, height, w int) ([]float32, int, int, []int, error) {
			return m.recLocal(crop, height, w)
		}
		if err := m.recognizeLines(lines, crops, widths, single, height, local); err != nil {
			return nil, wrap(err)
		}
		return lines, nil
	}
	for _, idx := range widthBatches(single, recBatch, recMaxRatio, recMinWidth, recMaxArea) {
		wm := 0
		for _, j := range idx {
			wm = max(wm, widths[j])
		}
		wm = (wm + recWidthStep - 1) / recWidthStep * recWidthStep
		x := make([]float32, len(idx)*height*wm)
		ws := make([]int64, len(idx))
		for k, j := range idx {
			for y := 0; y < height; y++ {
				copy(x[(k*height+y)*wm:], crops[j][y*widths[j]:(y+1)*widths[j]])
			}
			ws[k] = int64(widths[j])
		}
		xt, err := ort.NewTensor(ort.NewShape(int64(len(idx)), 1, int64(height), int64(wm)), x)
		if err != nil {
			return nil, wrap(err)
		}
		wt, err := ort.NewTensor(ort.NewShape(int64(len(idx))), ws)
		if err != nil {
			xt.Destroy()
			return nil, wrap(err)
		}
		outs := []ort.Value{nil, nil}
		err = m.rec.Run([]ort.Value{xt, wt}, outs)
		xt.Destroy()
		wt.Destroy()
		if err != nil {
			return nil, wrap(fmt.Errorf("indra rec: %w", err))
		}
		lens, ok1 := outs[0].(*ort.Tensor[int64])
		lg, ok2 := outs[1].(*ort.Tensor[float32])
		if !ok1 || !ok2 {
			for _, o := range outs {
				if o != nil {
					o.Destroy()
				}
			}
			return nil, wrap(fmt.Errorf("indra rec: unexpected output types"))
		}
		sh := lg.GetShape() // [batch, steps, classes]
		if len(sh) != 3 || int(sh[2]) != len(m.chars)+1 {
			for _, o := range outs {
				o.Destroy()
			}
			return nil, wrap(fmt.Errorf("indra rec: logits shape %v, the vocabulary has %d classes", sh, len(m.chars)+1))
		}
		steps, nc := int(sh[1]), int(sh[2])
		stride := float64(wm) / float64(max(steps, 1))
		for k, j := range idx {
			n := min(int(lens.GetData()[k]), steps)
			kept, at, c := ctcDecode(lg.GetData()[k*steps*nc:(k*steps+n)*nc], nc)
			m.fillLine(&lines[j], boxes[j], single[j], kept, at, c, stride)
		}
		for _, o := range outs {
			o.Destroy()
		}
	}
	return lines, nil
}

// fillLine sets a line's confidence and, when it reads well enough, its text and the page x of each peak. The crop
// starts at floor(x0 - padX*h) and was resized from its integer width single to the width given to the recogniser;
// stride is crop pixels per step.
func (m *Model) fillLine(l *Line, b Box, single int, kept []int64, at []int, c, stride float64) {
	l.Conf = c
	if c < minConf {
		return
	}
	l.Text = m.decode(kept)
	h := math.Max(1, b.Y1-b.Y0)
	ix0 := math.Floor(b.X0 - padX*h)
	f := (math.Ceil(b.X1+padX*h) - ix0) / float64(single)
	for i, id := range kept {
		l.Toks = append(l.Toks, Tok{id, ix0 + (float64(at[i])+0.5)*stride*f})
	}
}

// ctcDecode reads one line's logits (steps x nc, row-major, class 0 = blank) greedily: the best class per step,
// repeats and blanks dropped. It returns the kept class ids, the step of each and the line confidence, the mean
// over the kept steps of the softmax probability of the step's best class (indra-ocr 1.2.0's peak_prob).
func ctcDecode(logits []float32, nc int) (kept []int64, at []int, conf float64) {
	prev := -1
	var sum float64
	for t := 0; (t+1)*nc <= len(logits); t++ {
		row := logits[t*nc : (t+1)*nc]
		best := 0
		for c := 1; c < nc; c++ {
			if row[c] > row[best] {
				best = c
			}
		}
		if best != 0 && best != prev {
			var z float64
			for _, v := range row {
				z += math.Exp(float64(v - row[best]))
			}
			kept = append(kept, int64(best))
			at = append(at, t)
			sum += 1 / z
		}
		prev = best
	}
	if len(kept) > 0 {
		conf = sum / float64(len(kept))
	}
	return kept, at, conf
}
