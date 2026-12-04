// Package indra runs Datalab's Indra OCR models (ONNX Runtime) from Go:
// line detection, CTC line recognition and reading order. It is a port of the
// indra-ocr Python package's inference path (Apache-2.0 code, models under
// their own license, see the model card).
package indra

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

type meta struct {
	DetLongSide int    `json:"det_long_side"`
	RecHeight   int    `json:"rec_height"`
	RecWindow   int    `json:"rec_window"`
	Vocab       string `json:"vocab"`
}

type vocabJSON struct {
	Blank int      `json:"blank"`
	Chars []string `json:"chars"`
}

// Model holds the sessions of one Indra model directory.
type Model struct {
	det, rec, order *ort.DynamicAdvancedSession
	chars           []string
	longSide        int
	window          int
	hasCommands     bool // the vocabulary holds LaTeX command tokens (\\Delta)
	thumbH, thumbW  int  // the order model's line thumbnail size (rows, columns)

	dir      string
	threads  int
	rem      *remoteIndra // the stages that run on an inference server, nil when none does
	ctx      context.Context
	localMu  sync.Mutex // guards the lazy opening of the local sessions of a remote stage (see ensureLocal*)
	fbOpened [3]bool    // det, rec, order: the session was opened by an outage (closeFallback may close it)

	// Test hooks that replace the ONNX sessions of the local stages (a page the server does not take, and the
	// fallback in an outage).
	orderLocal func(g *Gray, lines []Line, feats []float32) (a, cls, same []float32, err error)
	detLocal   func(ink []float32, h, w int) (out []float32, c, oh, ow int, err error)
	recLocal   func(crop []float32, height, w int) (logits []float32, steps, nc int, keep []int, err error)
}

// Options of OpenWith.
type Options struct {
	// Infer, when it names Indra stages (indra_det, indra_rec, indra_order), runs those on the
	// inference server it describes; the other stages run on local ONNX Runtime sessions.
	Infer *docparser.InferSettings
}

// Open loads det.onnx, rec.onnx, order.onnx and meta.json from dir.
func Open(dir string, threads int) (*Model, error) { return OpenWith(dir, threads, Options{}) }

// OpenWith is Open with options. A stage that runs on the server needs no local model file or session.
func OpenWith(dir string, threads int, opt Options) (*Model, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var mt meta
	if err := json.Unmarshal(raw, &mt); err != nil {
		return nil, fmt.Errorf("indra meta.json: %w", err)
	}
	var v vocabJSON
	if err := json.Unmarshal([]byte(mt.Vocab), &v); err != nil {
		return nil, fmt.Errorf("indra vocab: %w", err)
	}
	if v.Blank != 0 {
		return nil, fmt.Errorf("indra vocab: only blank=0 is supported")
	}
	if mt.RecHeight != lineHeight {
		return nil, fmt.Errorf("indra: rec_height %d, expected %d", mt.RecHeight, lineHeight)
	}
	m := &Model{chars: v.Chars, longSide: mt.DetLongSide, window: max(1, mt.RecWindow)}
	for _, c := range v.Chars {
		if utf8.RuneCountInString(c) > 1 {
			m.hasCommands = true
		}
	}
	m.dir, m.threads = dir, threads
	if opt.Infer != nil {
		if stages := indraStagesOf(opt.Infer); len(stages) > 0 {
			if m.rem, err = newRemoteIndra(m, opt.Infer, stages); err != nil {
				return nil, err
			}
		}
	}
	if !m.rem.has(docparser.StageIndraDet) {
		if err := m.openDet(); err != nil {
			m.Close()
			return nil, err
		}
	}
	if !m.rem.has(docparser.StageIndraRec) {
		if err := m.openRec(); err != nil {
			m.Close()
			return nil, err
		}
	}
	// With a remote order stage the local model is opened when a page needs it (see orderLogits).
	if !m.rem.has(docparser.StageIndraOrder) {
		if err := m.openOrder(); err != nil {
			m.Close()
			return nil, err
		}
	}
	return m, nil
}

// openDet loads the local detector. It never downloads.
func (m *Model) openDet() (err error) {
	m.det, err = m.load("det.onnx", []string{"x"}, []string{"out"})
	return err
}

// openRec loads the local recogniser. onnxruntime_go does not check output names when it makes a session: they are
// read first, so a pre-1.2.0 recogniser fails here and not on the first page.
func (m *Model) openRec() error {
	if err := docparser.InitRuntime(); err != nil {
		return err
	}
	if _, outs, err := ort.GetInputOutputInfo(filepath.Join(m.dir, "rec.onnx")); err != nil {
		return fmt.Errorf("indra rec.onnx: %w", err)
	} else if err := checkRecOutputs(outs); err != nil {
		return err
	}
	var err error
	if m.rec, err = m.load("rec.onnx", []string{"x", "widths"}, []string{"lengths", "logits"}); err != nil {
		return fmt.Errorf("indra rec.onnx: %w", err)
	}
	return nil
}

func (m *Model) load(name string, in, out []string) (*ort.DynamicAdvancedSession, error) {
	b, err := os.ReadFile(filepath.Join(m.dir, name))
	if err != nil {
		return nil, err
	}
	return docparser.NewSession(b, in, out, m.threads)
}

// openOrder loads the local order model. The 1.2.0 one reads line thumbnails next to the line features.
func (m *Model) openOrder() error {
	if err := docparser.InitRuntime(); err != nil {
		return err
	}
	ins, _, err := ort.GetInputOutputInfo(filepath.Join(m.dir, "order.onnx"))
	if err != nil {
		return fmt.Errorf("indra order.onnx: %w", err)
	}
	if m.thumbH, m.thumbW, err = thumbShape(ins); err != nil {
		return err
	}
	m.order, err = m.load("order.onnx", []string{"feats", "mask", "thumbs", "has_img"}, []string{"a", "cls", "same"})
	return err
}

const redownload = "run gleann-plugin-docs models download --indra to fetch the 1.2.0 files"

// checkRecOutputs requires the 1.2.0 recogniser's [batch, steps, classes] logits output.
func checkRecOutputs(outs []ort.InputOutputInfo) error {
	for _, o := range outs {
		if o.Name == "logits" && len(o.Dimensions) == 3 {
			return nil
		}
	}
	return fmt.Errorf("indra rec.onnx has no logits output: the 1.2.0 recogniser is needed (%s)", redownload)
}

// thumbShape reads the order model's thumbs input, [batch, lines, 1, rows, columns], and returns rows and columns.
func thumbShape(ins []ort.InputOutputInfo) (h, w int, err error) {
	for _, in := range ins {
		if in.Name != "thumbs" {
			continue
		}
		d := in.Dimensions
		if len(d) != 5 || d[2] != 1 || d[3] <= 0 || d[4] <= 0 {
			return 0, 0, fmt.Errorf("indra order.onnx: thumbs input has dimensions %v, want [batch, lines, 1, rows, columns] (%s)", d, redownload)
		}
		return int(d[3]), int(d[4]), nil
	}
	return 0, 0, fmt.Errorf("indra order.onnx has no thumbs input: the 1.2.0 order model is needed (%s)", redownload)
}

// Close releases the sessions.
func (m *Model) Close() {
	if m == nil {
		return
	}
	m.rem.close()
	for _, s := range []*ort.DynamicAdvancedSession{m.det, m.rec, m.order} {
		if s != nil {
			s.Destroy()
		}
	}
}

func (m *Model) decode(ids []int64) string {
	toks := make([]string, 0, len(ids))
	for _, i := range ids {
		if i > 0 && int(i) <= len(m.chars) {
			toks = append(toks, m.chars[i-1])
		}
	}
	if !m.hasCommands {
		return strings.Join(toks, "")
	}
	var sb strings.Builder
	for k, t := range toks {
		sb.WriteString(t)
		// "\\alpha" + "x" must not read back as "\\alphax".
		if len(t) > 2 && t[0] == '\\' && isAlphaOnly(t[1:]) && k+1 < len(toks) {
			if r, _ := utf8.DecodeRuneInString(toks[k+1]); unicode.IsLetter(r) {
				sb.WriteByte(' ')
			}
		}
	}
	return sb.String()
}

func isAlphaOnly(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsLetter(r) }) < 0
}
