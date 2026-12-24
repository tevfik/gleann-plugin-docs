package engine

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// Remote inference: with an address set (GLEANN_DOCS_INFER_URL, or the infer_url
// setting), the layout, text-detection and text-recognition models run on a
// server that speaks the Open Inference Protocol instead of on local ONNX
// Runtime sessions. See README.md.
//
//	GLEANN_DOCS_INFER_URL            server address; empty = everything runs locally
//	GLEANN_DOCS_INFER_STAGES         layout,det,rec subset that runs remotely (default all)
//	GLEANN_DOCS_INFER_TOKEN          credential (read once, then removed from the environment)
//	GLEANN_DOCS_INFER_TOKEN_FILE     file holding the credential
//	GLEANN_DOCS_INFER_AUTH_HEADER    header that carries it (default: Authorization: Bearer)
//	GLEANN_DOCS_INFER_ALLOW_PLAINTEXT=1  allow http:// to another host with a credential
//	GLEANN_DOCS_INFER_BINARY=1       tensors as raw bytes instead of JSON numbers
//	GLEANN_DOCS_INFER_MODEL_LAYOUT / _DET / _REC   model names on the server
//	GLEANN_DOCS_INFER_STAGES also takes indra_det, indra_rec, indra_order for the indra engine
//	  (GLEANN_DOCS_INFER_MODEL_INDRA_DET / _REC / _ORDER, _INDRA_CLASSES, _INDRA_ORDER_LINES)
//	GLEANN_DOCS_INFER_TIMEOUT        seconds per call (default 60)
//	GLEANN_DOCS_INFER_MAX_INFLIGHT   concurrent calls (default 4)
//	GLEANN_DOCS_INFER_MAX_RESPONSE_MB  cap on a response (default 256)

// maxTokenFile bounds the credential file.
const maxTokenFile = 8 << 10

// inferToken returns the credential: the environment variable (which is then
// removed so that child processes do not inherit it), else the token file,
// else the settings file when it belongs to the same server.
func inferToken(url string) (string, error) {
	if v, ok := os.LookupEnv(docparser.InferTokenEnv); ok {
		_ = os.Unsetenv(docparser.InferTokenEnv)
		if t := strings.TrimSpace(v); t != "" {
			return t, nil
		}
	}
	if path := strings.TrimSpace(os.Getenv(docparser.InferTokenFileEnv)); path != "" {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("reading the token file: %w", underlying(err))
		}
		defer f.Close()
		buf := make([]byte, maxTokenFile+1)
		n, err := f.Read(buf)
		if err != nil && n == 0 {
			return "", fmt.Errorf("reading the token file: %w", underlying(err))
		}
		if n > maxTokenFile {
			return "", fmt.Errorf("the token file is larger than %d bytes", maxTokenFile)
		}
		return strings.TrimSpace(string(buf[:n])), nil
	}
	if c := config.Load(); c.InferToken != "" && oip.SameServer(c.InferURL, url) {
		return c.InferToken, nil
	}
	return "", nil
}

// underlying drops the path from an *os.PathError: the file name is not a secret
// but the message is shown to API clients.
func underlying(err error) error {
	if pe, ok := err.(*os.PathError); ok {
		return pe.Err
	}
	return err
}

// buildRemote reads the remote settings. It returns nil, nil when none is set.
func buildRemote(profile docparser.OCRProfile) (*docparser.Remote, error) {
	s, err := docparser.InferSettingsFromEnv(os.Getenv)
	if err != nil || s == nil {
		return nil, err
	}
	if pp, ind := docparser.SplitStages(s.Stages); len(pp) == 0 && len(ind) > 0 {
		log.Printf("[docling-onnx] %s names only Indra stages; the layout and PP-OCR models run locally (the Indra stages apply to the indra engine)", docparser.InferStagesEnv)
	}
	if s.Token, err = inferToken(s.URL); err != nil {
		return nil, err
	}
	return s.NewRemote(profile)
}

// remote returns the remote stage set of the page parser, if any.
func (e *EIFDoclingEngine) remote() *docparser.Remote {
	switch p := e.hybrid.(type) {
	case *docparser.Parser:
		return p.Remote()
	case *indra.Parser:
		return p.Remote()
	}
	return nil
}

// explainOutage tells an operator, in the message of an outage, why no local model took over when infer_fallback is
// error. (With local, the error already names the stage, the missing file and the remote error.)
func (e *EIFDoclingEngine) explainOutage(err error) error {
	if !errors.Is(err, oip.ErrInferUnavailable) || strings.Contains(err.Error(), "infer_fallback=error") { // legacy Office files convert twice
		return err
	}
	if r := e.remote(); r != nil && r.Fallback() == docparser.FallbackError {
		return fmt.Errorf("%w (infer_fallback=error: the local models are not used; set infer_fallback=local to read pages on this machine while the server is down)", err)
	}
	return err
}

// fallbackStatus describes the local fallback of the page parser: its mode, and for the mode local whether the
// files and ONNX Runtime it needs are installed.
func (e *EIFDoclingEngine) fallbackStatus() docparser.FallbackStatus {
	switch p := e.hybrid.(type) {
	case *docparser.Parser:
		return p.Fallback()
	case *indra.Parser:
		return p.Fallback()
	}
	return docparser.FallbackStatus{}
}

// noteTableFailure counts a layout failure on a digital page, whose text is
// kept as it is; the first one is logged.
func (e *EIFDoclingEngine) noteTableFailure(err error) {
	if e.remote() == nil {
		return
	}
	if e.tableFailures.Add(1) == 1 {
		log.Printf("[docling-onnx] remote layout failed on a page with a text layer (%v); such pages keep their plain text and tables are not detected until it recovers; further failures are only counted (see /health)", err)
	}
}

// InferenceReporter is implemented by engines that can run models remotely.
type InferenceReporter interface {
	// InferenceStatus describes the remote inference state for /health, or
	// returns nil when every stage runs locally. It never holds the address,
	// the credential or text from the server.
	InferenceStatus() map[string]any
}

// InferenceStatus reports the cached state of the remote stages; it never contacts the server.
func (e *EIFDoclingEngine) InferenceStatus() map[string]any {
	if e == nil {
		return nil
	}
	r := e.remote()
	if r == nil {
		return nil
	}
	st := r.Status()
	out := map[string]any{
		"ready":          st.Ready,
		"stages":         st.Stages,
		"wire":           r.Wire(),
		"table_failures": e.tableFailures.Load(),
		// What the remote stages are right now (the readiness probe's answer) and what an outage does.
		// "remote" is ready, not_probed, or the kind of the outage: unreachable, unauthorized, redirect,
		// model_missing, model_mismatch, timeout or not_ready.
		"remote":   "ready",
		"fallback": r.Fallback(),
		"status":   "ok",
	}
	fb := e.fallbackStatus()
	down := st.Probed && !st.Ready
	switch {
	case !st.Probed:
		out["remote"] = "not_probed"
	case down:
		out["remote"] = docparser.KindName(st.Reason)
	}
	if !st.Ready {
		out["reason"] = st.Reason
	}
	if r.BinaryRefused() {
		out["binary_refused"] = true // infer_binary is on, but the server only takes JSON
	}
	// Per remote stage: where it runs now. A stage whose remote is unavailable runs on its local model
	// ("fallback") or, when that cannot run, fails its conversions ("unavailable"); either way the remote
	// (accelerator) path is not in use and the inference status is "degraded".
	// A passed probe closes the circuit, but a server that answers ready and then refuses every call (an
	// overloaded one) still leaves every page on the local model: a stage whose last call ran on the fallback
	// stays "fallback", with its kind, until a call of that stage succeeds remotely.
	outages := r.StageOutages()
	states := map[string]any{}
	var worn []string
	for stage, where := range st.Stages {
		if where != "remote" {
			continue
		}
		s := map[string]any{"state": "remote"}
		if down {
			s["state"] = "unavailable"
			if fb.Mode == docparser.FallbackLocal && fb.Ready {
				s["state"] = "fallback"
			}
			s["kind"] = out["remote"]
		} else if kind := outages[stage]; kind != "" {
			s["state"] = "unavailable"
			if fb.Mode == docparser.FallbackLocal && fb.Ready {
				s["state"] = "fallback"
			}
			s["kind"] = kind
			worn = append(worn, stage)
		}
		states[stage] = s
	}
	out["stage_state"] = states
	if down || len(worn) > 0 {
		out["status"] = "degraded"
	}
	if !down && len(worn) > 0 {
		sort.Strings(worn)
		out["remote"] = outages[worn[0]]
	}
	if fb.Mode == docparser.FallbackLocal {
		out["fallback_ready"] = fb.Ready
		if !fb.Ready {
			out["fallback_missing"] = fb.Missing
		}
	}
	if st.Probed {
		out["checked_s_ago"] = int(st.CheckedAgo.Seconds())
	}
	return out
}
