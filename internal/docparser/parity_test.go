package docparser

import (
	"context"
	"fmt"
	"testing"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// ortModel serves one model file through a local ONNX Runtime session, the way
// an inference server loads the same bytes, and declares its real metadata.
func ortModel(t *testing.T, data []byte, sess *ort.DynamicAdvancedSession, inNames, outNames []string) *oiptest.Model {
	t.Helper()
	ins, outs, err := ort.GetInputOutputInfoWithONNXData(data)
	if err != nil {
		t.Fatal(err)
	}
	meta := func(infos []ort.InputOutputInfo) []oip.TensorMeta {
		var m []oip.TensorMeta
		for _, i := range infos {
			m = append(m, oip.TensorMeta{Name: i.Name, Datatype: "FP32", Shape: []int64(i.Dimensions)})
		}
		return m
	}
	return &oiptest.Model{Inputs: meta(ins), Outputs: meta(outs), Infer: func(in map[string]oip.Tensor) ([]oip.Tensor, error) {
		var vals []ort.Value
		for _, name := range inNames {
			x, ok := in[name]
			if !ok {
				return nil, fmt.Errorf("missing input %q", name)
			}
			shape := make([]int64, len(x.Shape))
			for i, d := range x.Shape {
				shape[i] = int64(d)
			}
			tv, err := ort.NewTensor(ort.NewShape(shape...), x.Data)
			if err != nil {
				return nil, err
			}
			defer tv.Destroy()
			vals = append(vals, tv)
		}
		res := make([]ort.Value, len(outNames))
		if err := sess.Run(vals, res); err != nil {
			return nil, err
		}
		defer destroyAll(res)
		var out []oip.Tensor
		for i, name := range outNames {
			tv, ok := res[i].(*ort.Tensor[float32])
			if !ok {
				return nil, fmt.Errorf("output %q is not FP32", name)
			}
			shape := make([]int, len(tv.GetShape()))
			for k, d := range tv.GetShape() {
				shape[k] = int(d)
			}
			out = append(out, oip.Tensor{Name: name, Shape: shape, Data: append([]float32(nil), tv.GetData()...)})
		}
		return out, nil
	}}
}

// The page parser must read a page the same through the remote client as
// through local sessions: the server here runs the same model bytes on ONNX
// Runtime, and FP32 survives the JSON round trip exactly, so the Markdown is
// byte for byte the same. It needs the models and the runtime (see
// newTestParser) and is skipped without them.
func TestRemoteMatchesLocalONNX(t *testing.T) {
	const intra = 2
	local := newTestParser(t, "latin") // skips when the runtime or the models are missing
	dir := ModelDir()
	p := ProfileLatin

	layoutData, err := loadModel(dir, LayoutModel)
	if err != nil {
		t.Fatal(err)
	}
	layoutSess, err := newSession(layoutData, []string{"image"}, layoutOutputs, intra)
	if err != nil {
		t.Fatal(err)
	}
	detData, _ := loadModel(dir, p.Det)
	recData, _ := loadModel(dir, p.Rec)
	detSess, err := newSingleIOSession(detData, intra)
	if err != nil {
		t.Fatal(err)
	}
	recSess, err := newSingleIOSession(recData, intra)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { layoutSess.Destroy(); detSess.Destroy(); recSess.Destroy() })
	detIn, detOut, _ := ort.GetInputOutputInfoWithONNXData(detData)
	recIn, recOut, _ := ort.GetInputOutputInfoWithONNXData(recData)

	srv := oiptest.New(t, map[string]*oiptest.Model{
		"layout_publaynet":   ortModel(t, layoutData, layoutSess, []string{"image"}, layoutOutputs),
		"ppocrv5_mobile_det": ortModel(t, detData, detSess, []string{detIn[0].Name}, []string{detOut[0].Name}),
		"ppocrv5_latin_rec":  ortModel(t, recData, recSess, []string{recIn[0].Name}, []string{recOut[0].Name}),
	})
	client, err := oip.New(oip.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := NewRemote(RemoteConfig{Client: client, Layout: "layout_publaynet", Det: "ppocrv5_mobile_det", Rec: "ppocrv5_latin_rec"})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := New(Options{ModelDir: dir, Profile: "latin", IntraThreads: intra, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rp.Close() })
	if err := remote.Probe(context.Background()); err != nil {
		t.Fatalf("the model files do not pass the plugin's own metadata checks: %v", err)
	}

	img := loadFixture(t)
	want, err := local.ParsePage(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	got, err := rp.ParsePage(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("remote Markdown differs from local:\n--- local\n%s\n--- remote\n%s", want, got)
	}
	lb, err := local.TableBoxes(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := rp.TableBoxes(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(lb) != fmt.Sprint(rb) {
		t.Errorf("table boxes: local %v, remote %v", lb, rb)
	}
}
