package docparser

import (
	"context"
	"fmt"

	ort "github.com/yalue/onnxruntime_go"
)

// A stage runner executes one model on plain float32 tensors. The page parser
// holds only these interfaces, so a stage runs either on a local ONNX Runtime
// session or on a remote inference server (see remote.go) and the pre- and
// post-processing around it is the same code.
//
// The returned slices belong to the caller.
type (
	// layoutRunner takes the 3 x 800 x 608 image and returns the four
	// per-stride class score maps and the four box distribution maps.
	layoutRunner interface {
		Run(ctx context.Context, chw []float32) (scores, regs [4][]float32, err error)
		Close() error
	}
	// detRunner takes an [1,3,h,w] image and returns the [1,1,oh,ow] probability map.
	detRunner interface {
		Run(ctx context.Context, data []float32, h, w int) (prob []float32, oh, ow int, err error)
		Close() error
	}
	// recRunner takes [n,3,48,w] line crops and returns [n,steps,classes] class probabilities.
	recRunner interface {
		Run(ctx context.Context, data []float32, n, w int) (probs []float32, steps, classes int, err error)
		Close() error
	}
)

func destroyAll(vals []ort.Value) {
	for _, v := range vals {
		if v != nil {
			v.Destroy()
		}
	}
}

type ortLayout struct{ sess *ort.DynamicAdvancedSession }

func (l *ortLayout) Run(ctx context.Context, chw []float32) (scores, regs [4][]float32, err error) {
	if err := ctx.Err(); err != nil {
		return scores, regs, err
	}
	in, err := ort.NewTensor(ort.NewShape(1, 3, layoutInH, layoutInW), chw)
	if err != nil {
		return scores, regs, err
	}
	defer in.Destroy()
	outs := make([]ort.Value, len(layoutOutputs))
	if err := l.sess.Run([]ort.Value{in}, outs); err != nil {
		return scores, regs, fmt.Errorf("layout inference: %w", err)
	}
	defer destroyAll(outs)
	for i := 0; i < 4; i++ {
		s, ok1 := outs[i].(*ort.Tensor[float32])
		r, ok2 := outs[4+i].(*ort.Tensor[float32])
		if !ok1 || !ok2 {
			return scores, regs, fmt.Errorf("layout model returned unexpected output types")
		}
		scores[i], regs[i] = append([]float32(nil), s.GetData()...), append([]float32(nil), r.GetData()...)
	}
	return scores, regs, nil
}

func (l *ortLayout) Close() error {
	if l == nil || l.sess == nil {
		return nil
	}
	return l.sess.Destroy()
}

type ortDet struct{ sess *ort.DynamicAdvancedSession }

func (d *ortDet) Run(ctx context.Context, data []float32, h, w int) ([]float32, int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	in, err := ort.NewTensor(ort.NewShape(1, 3, int64(h), int64(w)), data)
	if err != nil {
		return nil, 0, 0, err
	}
	defer in.Destroy()
	outs := []ort.Value{nil}
	if err := d.sess.Run([]ort.Value{in}, outs); err != nil {
		return nil, 0, 0, fmt.Errorf("text detection: %w", err)
	}
	defer destroyAll(outs)
	prob, ok := outs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, 0, 0, fmt.Errorf("text detector returned an unexpected output type")
	}
	shape := prob.GetShape()
	if len(shape) != 4 {
		return nil, 0, 0, fmt.Errorf("text detector output has shape %v", shape)
	}
	return append([]float32(nil), prob.GetData()...), int(shape[2]), int(shape[3]), nil
}

func (d *ortDet) Close() error {
	if d == nil || d.sess == nil {
		return nil
	}
	return d.sess.Destroy()
}

type ortRec struct{ sess *ort.DynamicAdvancedSession }

func (r *ortRec) Run(ctx context.Context, data []float32, n, w int) ([]float32, int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	in, err := ort.NewTensor(ort.NewShape(int64(n), 3, recHeight, int64(w)), data)
	if err != nil {
		return nil, 0, 0, err
	}
	defer in.Destroy()
	outs := []ort.Value{nil}
	if err := r.sess.Run([]ort.Value{in}, outs); err != nil {
		return nil, 0, 0, fmt.Errorf("text recognition: %w", err)
	}
	defer destroyAll(outs)
	logits, ok := outs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, 0, 0, fmt.Errorf("recogniser returned an unexpected output type")
	}
	shape := logits.GetShape()
	if len(shape) != 3 || int(shape[0]) != n {
		return nil, 0, 0, fmt.Errorf("recogniser output has shape %v for %d lines", shape, n)
	}
	return append([]float32(nil), logits.GetData()...), int(shape[1]), int(shape[2]), nil
}

func (r *ortRec) Close() error {
	if r == nil || r.sess == nil {
		return nil
	}
	return r.sess.Destroy()
}
