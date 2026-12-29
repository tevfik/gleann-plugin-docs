package engine

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	_ "image/jpeg" // image decoder for .jpg/.jpeg inputs

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/tesseract"
)

// pageParser is what the engine needs from an ONNX page parser. Both
// docparser.Parser (layout model + PP-OCR) and indra.Parser satisfy it.
type pageParser interface {
	ParsePage(ctx context.Context, img image.Image) (string, error)
	TableBoxes(ctx context.Context, img image.Image) ([]image.Rectangle, error)
	Close() error
}

// regionReader is what a page parser needs for the text inside the pictures of digital pages (pictureTexts): its
// layout blocks and the text of one region. docparser.Parser and indra.Parser have it; the Tesseract runner has
// no layout blocks, so the pictures of digital pages are not read with it.
type regionReader interface {
	LayoutBlocks(img image.Image) ([]docparser.BoundingBox, error)
	ReadRegion(ctx context.Context, img image.Image, rect image.Rectangle) (string, error)
}

// layerReader is a page parser that would read every line of a digital page to find its tables: given the words of
// the text layer it reads only the lines that are not in it. indra.Parser has it; PP-OCR finds tables without text.
type layerReader interface {
	ReadWithLayer(ctx context.Context, img image.Image, words []docparser.LayerWord) error
}

// The ONNX hybrid page parser (layout model + PP-OCR) does two jobs:
//   - on digital PDF pages it finds tables (the text layer alone flattens them),
//     and the page is then rebuilt from the layout blocks;
//   - on scanned pages it is the fast OCR fallback when the Granite VLM
//     (10-17 s per page on CPU) is unavailable or over its page budget.
//
// The engine picks the route per page; see convertPDF. It starts by itself when
// its models and libonnxruntime are installed.
//
//	GLEANN_DOCLING_ONNX=1            force it on (downloads missing models)
//	GLEANN_DOCLING_ONNX=0            force it off (default: on when installed)
//	GLEANN_DOCLING_OCR_PROFILE       latin (default, includes Turkish) | chinese
//	GLEANN_DOCLING_DPI               rasterisation DPI for PDF pages (default 150)
//	GLEANN_DOCLING_ONNX_DEEP=1       send tables to the VLM (needs GLEANN_DOCLING_VLM=1)
//	GLEANN_DOCLING_FIGURE_TEXT=0     do not read the text inside pictures on digital PDF pages (default: read it)
//	GLEANN_DOCLING_LAYOUT_ALL_PAGES=1  run the layout on every digital PDF page (default: only on pages with a
//	                                 picture or table-like text)
//	GLEANN_DOCPARSER_OFFLINE=1       never download missing models
//	GLEANN_DOCLING_ONNX_ENGINE=indra use Datalab's Indra OCR models instead of layout + PP-OCR
//	GLEANN_DOCLING_PREFER_INDRA=1    in auto mode, prefer installed Indra models before layout + PP-OCR
//	GLEANN_INDRA_MODELS              Indra model directory (default ~/.gleann/models/indra)
//	GLEANN_DOCLING_ONNX_ENGINE=tesseract  read scanned pages and images with the external tesseract command
//	GLEANN_TESSERACT_LANGS           tesseract languages, e.g. tur+eng (default eng)
//	GLEANN_TESSERACT_BIN             path of the tesseract executable (default: tesseract on PATH)
//
// `gleann-plugin-docs tui` writes the same choices to ~/.gleann/docs.json; variables win over the file.
const (
	envEngine      = "GLEANN_DOCLING_ONNX_ENGINE"
	envPreferIndra = "GLEANN_DOCLING_PREFER_INDRA"
	envONNX        = "GLEANN_DOCLING_ONNX"
	envProfile     = "GLEANN_DOCLING_OCR_PROFILE"
	envDPI         = "GLEANN_DOCLING_DPI"
	envDeep        = "GLEANN_DOCLING_ONNX_DEEP"
	envFigure      = "GLEANN_DOCLING_FIGURE_TEXT"
	envOffline     = "GLEANN_DOCPARSER_OFFLINE"

	defaultHybridDPI = 150
)

// envLayoutAll restores the layout run on every digital PDF page (see convertPDF).
const envLayoutAll = "GLEANN_DOCLING_LAYOUT_ALL_PAGES"

// onnxEnabled reports an explicit request for the parser; onnxDisabled an
// explicit refusal. With neither it starts only if already installed.
func onnxEnabled() bool  { return envTrue(envONNX) }
func onnxDisabled() bool { return envExplicitlyDisabled(envONNX) }

// onnxInstalled reports whether libonnxruntime and every local model of the
// profile are present, so the parser can start without downloading anything.
// Stages that run on a remote server need neither (see docparser.StageModels).
func onnxInstalled(profile docparser.OCRProfile, remote *docparser.Remote) bool {
	if docparser.NeedsONNXRuntime(remote) {
		if _, err := docparser.FindORTLibrary(); err != nil {
			return false
		}
	}
	for _, m := range docparser.StageModels(profile, remote) {
		if docparser.VerifyModel(docparser.ModelDir(), m) != nil {
			return false
		}
	}
	return true
}

// preferIndraInAuto reports whether automatic engine selection should try
// installed Indra weights before Layout + PP-OCR. Explicit GLEANN_DOCLING_ONNX=1
// (EnginePaddle) or an explicit non-auto GLEANN_DOCLING_ONNX_ENGINE overrides it.
func preferIndraInAuto() bool {
	if !envTrue(envPreferIndra) || onnxEnabled() {
		return false
	}
	eng := strings.TrimSpace(os.Getenv(envEngine))
	return eng == "" || strings.EqualFold(eng, "auto")
}

func hybridDPI() int {
	if v, err := strconv.Atoi(os.Getenv(envDPI)); err == nil && v >= 72 && v <= 600 {
		return v
	}
	return defaultHybridDPI
}

// initHybrid loads the ONNX parser when it is enabled. A failure is logged and
// leaves the engine without it: text layers, Office files and the VLM keep working.
func (e *EIFDoclingEngine) initHybrid() { e.initHybridWith(e.vlmUsable) }

// initHybridWith is initHybrid with the check whether the VLM is usable: a
// caller that holds e.mu passes vlmUsableLocked.
func (e *EIFDoclingEngine) initHybridWith(vlmUsable func() bool) {
	// Tesseract is not an ONNX model: GLEANN_DOCLING_ONNX=0 does not switch it
	// off, and the engine is the only way it starts.
	if strings.EqualFold(os.Getenv(envEngine), "tesseract") {
		if os.Getenv(docparser.InferURLEnv) != "" {
			log.Printf("[docling-tesseract] %s is set but the tesseract engine reads pages with the local tesseract command; it is unused", docparser.InferURLEnv)
		}
		e.initTesseract()
		return
	}
	if onnxDisabled() {
		return
	}
	if strings.EqualFold(os.Getenv(envEngine), "indra") {
		opt, remote, err := indraOptions()
		if err != nil {
			// A broken remote setting must not quietly turn into local OCR or another parser.
			log.Printf("[docling-indra] remote inference is configured but unusable, so the page parser is off: %v", err)
			return
		}
		if e.initIndra(opt) {
			return
		}
		if remote {
			log.Printf("[docling-indra] remote Indra stages are configured: no fallback to layout + PP-OCR")
			return
		}
		log.Printf("[docling-indra] falling back to layout + PP-OCR when it is installed")
	} else if preferIndraInAuto() {
		if opt, remote, err := indraOptions(); err == nil && (remote || indra.Installed(indra.ModelDir())) {
			if e.initIndra(opt) {
				return
			}
		}
	}
	profile, err := docparser.ProfileByName(os.Getenv(envProfile))
	if err != nil {
		if onnxEnabled() {
			log.Printf("[docling-onnx] %v", err)
		}
		return
	}
	remote, err := buildRemote(profile)
	if err != nil {
		// A broken remote setting must not quietly turn into local OCR: the
		// parser stays off and pages that need OCR fail until it is fixed.
		log.Printf("[docling-onnx] remote inference is configured but unusable, so the page parser is off: %v", err)
		return
	}
	// Asking for a server is asking for the parser; otherwise start only when installed.
	if remote == nil && !onnxEnabled() && !onnxInstalled(profile, nil) {
		return // automatic mode: only when it is already installed
	}

	// A server is set, so nobody asked for local models: files for the stages that stay on this machine are only of
	// use with ONNX Runtime, without which the parser cannot start.
	useless := false
	if remote != nil && !onnxEnabled() && docparser.NeedsONNXRuntime(remote) {
		_, err := docparser.FindORTLibrary()
		useless = err != nil
	}
	if useless {
		log.Printf("[docling-onnx] some stages run on this machine but ONNX Runtime is not installed: no model is downloaded (`gleann-plugin-docs models download` installs both)")
	} else if !envTrue(envOffline) {
		specs := docparser.StageModels(profile, remote)
		err := docparser.EnsureModels(context.Background(), docparser.ModelDir(), specs, func(s string) {
			if strings.HasPrefix(s, "downloaded") {
				log.Printf("[docling-onnx] %s", s)
			}
		})
		if err != nil {
			log.Printf("[docling-onnx] model download failed: %v", err)
		}
	}

	opts := docparser.Options{Profile: profile.Name, Remote: remote, Level: levelPage}
	if envTrue(envDeep) && vlmUsable() {
		opts.Deep = &eifDeep{e: e}
	}
	p, err := docparser.New(opts)
	if err != nil {
		remote.Close()
		log.Printf("[docling-onnx] disabled: %v", err)
		return
	}
	e.hybrid = p
	if remote == nil {
		log.Printf("[docling-onnx] ready (profile=%s, %d dpi, deep tables=%v)", profile.Name, hybridDPI(), opts.Deep != nil)
		return
	}
	e.startRemote(remote, "[docling-onnx]", profile.Name, opts.Deep != nil)
}

// startRemote probes the server once (at most 5 s) and starts the background
// probe. A server that is not up yet does not stop the plugin: pages that need
// OCR fail with a 503 until it is.
func (e *EIFDoclingEngine) startRemote(r *docparser.Remote, tag, profile string, deep bool) {
	stages := ""
	st := r.Status().Stages
	for _, s := range append(append([]string{}, docparser.Stages...), docparser.IndraStages...) {
		if v, ok := st[s]; ok {
			stages += fmt.Sprintf(" %s=%s", s, v)
		}
	}
	if err := r.Probe(context.Background()); err != nil {
		log.Printf(tag+" remote inference at %s is not ready yet (%s); pages that need OCR fail until it is. Retrying every 30 s.", r.Host(), r.Status().Reason)
		log.Printf(tag+" detail: %s", r.Detail())
	} else {
		log.Printf(tag+" remote inference at %s is ready", r.Host())
	}
	r.Start()
	log.Printf("%s ready (profile=%s, stages:%s, %d dpi, deep tables=%v)", tag, profile, stages, hybridDPI(), deep)
}

// indraOptions reads the remote inference settings for the Indra engine: the Indra stages (indra_det, indra_rec,
// indra_order) named in GLEANN_DOCS_INFER_STAGES run on the server, the others locally. With no address or no
// Indra stage named, everything runs locally as before.
func indraOptions() (opt indra.Options, remote bool, err error) {
	s, err := docparser.InferSettingsFromEnv(os.Getenv)
	if err != nil || s == nil {
		return opt, false, err
	}
	if _, ind := docparser.SplitStages(s.Stages); len(ind) == 0 {
		if os.Getenv(docparser.InferURLEnv) != "" {
			log.Printf("[docling-indra] %s is set but names no Indra stage (indra_det, indra_rec, indra_order): the Indra models run locally", docparser.InferStagesEnv)
		}
		return opt, false, nil
	}
	if s.Token, err = inferToken(s.URL); err != nil {
		return opt, false, err
	}
	opt.Infer = s
	return opt, true, nil
}

// initIndra starts the Indra OCR parser. The models are not downloaded
// automatically (their license differs from the code's: read it first); a
// missing directory or runtime is logged and reported as false so that the
// caller can use the other parser instead of dropping scanned pages.
func (e *EIFDoclingEngine) initIndra(opt indra.Options) bool {
	dir := indra.ModelDir()
	threads := min(4, runtime.NumCPU())
	p, err := indra.NewParserWith(dir, threads, opt)
	if err != nil {
		log.Printf("[docling-indra] disabled: %v (models expected in %s, see `gleann-plugin-docs models download --indra`)", err, dir)
		return false
	}
	e.hybrid = p
	if r := p.Remote(); r != nil {
		e.startRemote(r, "[docling-indra]", "indra", false)
		return true
	}
	log.Printf("[docling-indra] ready (%s, %d dpi)", dir, hybridDPI())
	return true
}

// initTesseract installs the Tesseract reader. It never fails and never looks
// for the binary now: a missing executable or a bad language list is reported
// by every page that needs OCR (see tesseract.ErrUnusable), so the plugin
// starts and the formats that need no OCR keep working.
func (e *EIFDoclingEngine) initTesseract() {
	r := tesseract.New(tesseract.Options{
		DPI:       hybridDPI(),
		MaxOutput: MaxMarkdownBytes(),
		TempDir:   TempDir(),
	})
	e.hybrid = r
	if r.Available() {
		log.Printf("[docling-tesseract] ready (languages=%s, %d dpi)", r.Langs(), hybridDPI())
	} else {
		log.Printf("[docling-tesseract] selected but not usable yet: pages that need OCR will fail until it is fixed (languages=%s)", r.Langs())
	}
}

// tesseractReader returns the Tesseract reader when it is the selected engine.
func (e *EIFDoclingEngine) tesseractReader() *tesseract.Runner {
	r, _ := e.hybrid.(*tesseract.Runner)
	return r
}

// hybridUsable reports whether the page parser can read pages now. The ONNX
// parsers are usable once loaded; Tesseract also needs its executable.
func (e *EIFDoclingEngine) hybridUsable() bool {
	if e.hybrid == nil {
		return e.hybridUnloaded
	}
	if r := e.tesseractReader(); r != nil {
		return r.Available()
	}
	return true
}

// fatalOCR reports an OCR error that every other page would hit as well (the
// tesseract executable or language data is missing, or the remote inference
// server is down or does not match): the conversion stops with that error
// instead of skipping page after page and returning a partial document.
func fatalOCR(err error) bool {
	return errors.Is(err, tesseract.ErrUnusable) || errors.Is(err, oip.ErrInferUnavailable)
}

// pageFailure turns an error from reading a scanned page or picture into the
// error that ends the conversion, by whose fault it is:
//   - an unavailable server or tesseract stays as it is (503), as do typed
//     errors and a cancelled context;
//   - a failure that belongs to this document becomes ErrPageUnreadable (422),
//     naming the page: a stage that answers 400, 413, 415 or 422 for the input,
//     or a picture that does not decode;
//   - a failure of the inference server is ErrBackendUnavailable (503): a 5xx
//     or 408, an answer that does not match the request (not JSON, a missing
//     output, the wrong model, over the bound it implies), and a page with more
//     lines than the order stage takes when no local order model can read it.
//     A client that retries later may get through; 422 would mark a good
//     document as unreadable for good;
//   - anything else (a VLM that cannot load, a full disk, a crashed pdftoppm,
//     a local model that fails to run, a stage that answers 405 or 409) is
//     ErrInternal (500).
//
// A scanned page fails whatever the length of its text layer: the layer is not
// returned in place of a page that could not be read.
func pageFailure(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case fatalOCR(err), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, ErrCorruptInput), errors.Is(err, ErrBackendUnavailable), errors.Is(err, ErrTooLarge),
		errors.Is(err, ErrPageUnreadable), errors.Is(err, ErrInternal):
		return err
	case documentFault(err):
		return fmt.Errorf("%w: %s: %w", ErrPageUnreadable, what, err)
	case serverFault(err):
		return fmt.Errorf("%w: %s: %w", ErrBackendUnavailable, what, err)
	}
	return fmt.Errorf("%w: %s: %w", ErrInternal, what, err)
}

// documentFault reports a reading failure that the document causes: the stage
// says the input is bad, or the picture is not a decodable image.
func documentFault(err error) bool {
	var se *oip.StatusError
	switch {
	case errors.As(err, &se):
		switch se.Code {
		case 400, 413, 415, 422:
			return true
		}
		return false
	case errors.Is(err, image.ErrFormat), errors.Is(err, io.ErrUnexpectedEOF):
		return true
	}
	return false
}

// serverFault reports a failure of the inference server that a later attempt
// may not meet (see pageFailure).
func serverFault(err error) bool {
	var se *oip.StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 || se.Code == 408
	}
	return errors.Is(err, oip.ErrBadResponse) || errors.Is(err, oip.ErrResponseTooLarge) || errors.Is(err, indra.ErrOrderLimit)
}

// canReadScanned reports whether pages without a text layer can be read at all.
func (e *EIFDoclingEngine) canReadScanned() bool {
	return e.hybrid != nil || e.vlmUsable()
}

// readScanned reads a page or image that has no text layer. Granite-Docling is
// the primary reader (it also recovers tables and formulas); the ONNX parser
// takes over when the VLM is unavailable, fails, finds nothing, or allowVLM is
// false (page budget spent). usedVLM reports whether the VLM did the work.
func (e *EIFDoclingEngine) readScanned(ctx context.Context, imagePath string, allowVLM bool) (md string, usedVLM bool, err error) {
	if allowVLM && e.vlmUsable() {
		md, err = e.convertImage(imagePath)
		if err == nil && strings.TrimSpace(md) != "" {
			return md, true, nil
		}
		if err != nil {
			log.Printf("[docling-eif] %s: VLM failed: %v", filepath.Base(imagePath), err)
		}
	}
	if e.hybrid != nil {
		md, err = e.convertPageHybrid(ctx, imagePath)
		if err != nil {
			log.Printf("[docling-onnx] %s: %v", filepath.Base(imagePath), err)
		}
		return md, false, err
	}
	if err == nil {
		err = fmt.Errorf("neither OCR nor the VLM is available for %s (install the ONNX models and set GLEANN_DOCLING_ONNX=1, or install the VLM and set GLEANN_DOCLING_VLM=1)", filepath.Base(imagePath))
	}
	return "", false, err
}

// convertPage reads an image file (png/jpg) without a page budget.
func (e *EIFDoclingEngine) convertPage(ctx context.Context, imagePath string) (string, error) {
	md, _, err := e.readScanned(ctx, imagePath, true)
	return md, err
}

func (e *EIFDoclingEngine) convertPageHybrid(ctx context.Context, imagePath string) (string, error) {
	// Tesseract reads a PNG file itself: after the same size check as the
	// decoder path, skip the decode and re-encode of the page.
	if fr, ok := e.hybrid.(*tesseract.Runner); ok && strings.EqualFold(filepath.Ext(imagePath), ".png") {
		if err := checkImageFile(imagePath); err != nil {
			return "", fmt.Errorf("%s: %w", filepath.Base(imagePath), err)
		}
		return fr.ParseFile(ctx, imagePath)
	}
	img, err := decodeImage(imagePath)
	if err != nil {
		return "", err
	}
	return e.hybrid.ParsePage(ctx, img)
}

func decodeImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := decodeImageFrom(f)
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", filepath.Base(path), err)
	}
	return img, nil
}

// imageFile is what decodeImageFrom reads.
type imageFile interface {
	io.ReadSeeker
	io.ReaderAt
}

// decodeImageFrom checks the size of a picture, decodes it and turns it upright.
func decodeImageFrom(f imageFile) (image.Image, error) {
	if err := checkImageConfig(f, MaxPixels()); err != nil {
		return nil, err
	}
	img, err := decodeImageSafe(f)
	if err != nil {
		return nil, err
	}
	return docparser.Upright(img, imageOrientation(f)), nil
}

// eifDeep sends table regions to Granite-Docling through eif-runtime with a
// box-guided prompt. It is only wired in when GLEANN_DOCLING_ONNX_DEEP=1.
type eifDeep struct {
	e *EIFDoclingEngine
}

func (d *eifDeep) Recognize(ctx context.Context, page image.Image, box docparser.BoundingBox) (string, error) {
	prompt, err := deepPrompt(box)
	if err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(TempDir(), "gleann_deep_*.png")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if err := png.Encode(tmp, page); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return d.e.runVision(tmp.Name(), prompt)
}

// pageDPI is the resolution PDF pages are rasterised at. The latin OCR profile
// reads 150 dpi as well as 300 (see ONNX_BACKEND.md), so both paths default to
// 150; GLEANN_DOCLING_DPI raises it for the OCR path, e.g. for the chinese profile.
func (e *EIFDoclingEngine) pageDPI() int {
	if e.hybrid != nil {
		return hybridDPI()
	}
	return 150
}

// deepPrompt builds the box-guided Granite-Docling prompt for a region; the
// coordinates are on the model's 0..500 grid.
func deepPrompt(box docparser.BoundingBox) (string, error) {
	n := box.NormCoords
	loc := fmt.Sprintf("<loc_%d><loc_%d><loc_%d><loc_%d>", n[0], n[1], n[2], n[3])
	switch box.Type {
	case docparser.TypeTable:
		return "Convert table at " + loc + " to OTSL.", nil
	case docparser.TypeChart, docparser.TypeFigure:
		return "Convert chart at " + loc + " to markdown table.", nil
	case docparser.TypeFormula:
		return "Convert formula at " + loc + " to latex.", nil
	}
	return "", fmt.Errorf("deep recogniser does not handle %s blocks", box.Type)
}
