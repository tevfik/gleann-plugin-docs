package engine

/*
#cgo CFLAGS: -I${SRCDIR}/../../ext/bitllm.c/include -O3
#cgo linux CFLAGS: -fopenmp
#cgo windows CFLAGS: -fopenmp
#cgo linux LDFLAGS: ${SRCDIR}/../../ext/bitllm.c/build/libbitllm.a -fopenmp -lpthread -lm
#cgo darwin LDFLAGS: ${SRCDIR}/../../ext/bitllm.c/build/libbitllm.a -lm
#cgo windows LDFLAGS: ${SRCDIR}/../../ext/bitllm.c/build/libbitllm.a -lm
#include "bitllm.h"
#include "eif_llm.h"
#ifdef _OPENMP
#include <omp.h>
#endif
#include <stdlib.h>
#include <string.h>
#ifdef __GLIBC__
#include <malloc.h>
#endif

// docling_trim_heap gives the free pages of the C heap back to the system.
// Only glibc keeps them and has malloc_trim.
static void docling_trim_heap(void) {
#ifdef __GLIBC__
    malloc_trim(0);
#endif
}

typedef struct {
    char *buf;
    size_t cap;
    size_t len;
} docling_buf_t;

static void docling_token_collector(const char *piece, int token_id, void *user_data) {
    docling_buf_t *b = (docling_buf_t *)user_data;
    if (!piece || !b) return;
    size_t plen = strlen(piece);
    if (b->len + plen + 1 >= b->cap) {
        size_t new_cap = (b->cap * 2) > (b->len + plen + 65536) ? (b->cap * 2) : (b->len + plen + 65536);
        char *new_buf = (char *)realloc(b->buf, new_cap);
        if (!new_buf) return;
        b->buf = new_buf;
        b->cap = new_cap;
    }
    memcpy(b->buf + b->len, piece, plen);
    b->len += plen;
    b->buf[b->len] = '\0';
}

static void docling_set_threads(int n) {
#ifdef _OPENMP
    if (n > 0) omp_set_num_threads(n);
#endif
}

// nthr is applied inside the call: the OpenMP team size is per OS thread and cgo calls may land on any thread.
static char *c_run_docling_vision(eif_llm_t *llm, const char *image_path, const char *prompt, int max_tokens, float rep_penalty, int nthr) {
    if (!llm || !image_path) return NULL;
    docling_set_threads(nthr);

    docling_buf_t b;
    b.cap = 65536;
    b.len = 0;
    b.buf = (char *)malloc(b.cap);
    if (!b.buf) return NULL;
    b.buf[0] = '\0';

    eif_llm_gen_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    cfg.max_new_tokens = max_tokens > 0 ? max_tokens : 1024;
    cfg.temperature = 0.0f; // greedy argmax for OCR
    cfg.top_p = 0.90f;
    cfg.repetition_penalty = rep_penalty;
    cfg.eos_token_id = -1;

    const char *p = prompt ? prompt : "Convert this page to docling.";
    int res = eif_llm_generate_vision_docling(llm, image_path, p, &cfg, docling_token_collector, &b);
    if (res < 0) {
        free(b.buf);
        return NULL;
    }
    return b.buf;
}

// Page pipelining: the encoder of page i+1 and the decoder of page i run on different threads; each helper
// sets the OpenMP team size of its own OS thread inside the same C call.
static int c_encode_page(eif_llm_t *llm, const char *image_path, int nthr, eif_llm_vision_input_t *out) {
    docling_set_threads(nthr);
    return eif_llm_encode_vision_docling(llm, image_path, out);
}

static char *c_generate_page(eif_llm_t *llm, const eif_llm_vision_input_t *vin, const char *prompt, int max_tokens,
                             float rep_penalty, int nthr) {
    docling_set_threads(nthr);
    docling_buf_t b;
    b.cap = 65536;
    b.len = 0;
    b.buf = (char *)malloc(b.cap);
    if (!b.buf) return NULL;
    b.buf[0] = '\0';

    eif_llm_gen_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    cfg.max_new_tokens = max_tokens > 0 ? max_tokens : 1024;
    cfg.temperature = 0.0f;
    cfg.top_p = 0.90f;
    cfg.repetition_penalty = rep_penalty;
    cfg.eos_token_id = -1;

    int res = eif_llm_generate_vision_docling_from(llm, vin, prompt ? prompt : "Convert this page to docling.", &cfg,
                                                   docling_token_collector, &b);
    if (res < 0) {
        free(b.buf);
        return NULL;
    }
    return b.buf;
}
*/
import "C"
import (
	"context"
	"errors"
	"fmt"
	"image"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/tevfik/gleann-plugin-docs/internal/datadir"
	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/parser"
)

// EIFDoclingEngine runs IBM Docling Granite BitNet vision inference via eif-runtime.
type EIFDoclingEngine struct {
	llm            C.eif_llm_t
	modelPath      string
	tokenizerPath  string
	loaded         bool
	mu             sync.Mutex
	hybrid         pageParser // ONNX page parser (docparser or Indra): table pages of digital PDFs, OCR fallback
	hybridUnloaded bool       // true when UnloadIdle closed hybrid; EnsureReady reloads it on demand
	vlmFailed      bool       // lazy VLM load failed once; do not retry per page

	tableFailures atomic.Int64 // remote layout failures on digital pages (their text is kept)

	tools    toolCache                    // cached PATH lookups for BackendStatus
	lookPath func(string) (string, error) // exec.LookPath unless a test replaces it
}

// NewEIFDoclingEngine initializes the CGO eif-runtime model engine.
func NewEIFDoclingEngine(modelPath, tokenizerPath string) (*EIFDoclingEngine, error) {
	resolvedModel, resolvedTok := resolveModelPaths(modelPath, tokenizerPath)
	eng := &EIFDoclingEngine{
		modelPath:     resolvedModel,
		tokenizerPath: resolvedTok,
	}

	defer eng.initHybrid() // after the VLM (if any) is loaded, so the deep path can use it

	if !vlmEnabled() {
		// Not loaded up front; it is loaded on the first scanned page that needs it.
		if eng.vlmUsable() {
			log.Printf("[docling-eif] VLM will load on demand for scanned pages and images (GLEANN_DOCLING_VLM=0 disables it)")
		} else {
			log.Printf("[docling-eif] VLM unavailable (disabled or model not found); scanned pages use the ONNX parser if installed")
		}
		return eng, nil
	}

	if err := eng.loadModelLocked(); err != nil {
		return eng, err
	}
	return eng, nil
}

func (e *EIFDoclingEngine) loadModelLocked() error {
	if e.loaded {
		return nil
	}
	if e.modelPath == "" {
		return fmt.Errorf("%w: no docling model found (checked --model, GLEANN_DOCLING_MODEL, and ~/.gleann/models)", ErrBackendUnavailable)
	}

	configureThreads()

	cModel := C.CString(e.modelPath)
	defer C.free(unsafe.Pointer(cModel))

	var cTok *C.char
	if e.tokenizerPath != "" {
		cTok = C.CString(e.tokenizerPath)
		defer C.free(unsafe.Pointer(cTok))
	}

	ret := C.eif_llm_load(&e.llm, cModel, cTok, nil, 0)
	if ret != 0 {
		return fmt.Errorf("eif_llm_load failed with code %d for model %s", int(ret), e.modelPath)
	}

	e.loaded = true
	log.Printf("[docling-eif] successfully loaded model: %s", e.modelPath)
	return nil
}

// ImageTextAvailable reports whether OCR or the VLM is configured, i.e.
// whether embedded pictures are read (docx, pptx, epub) and PDFs without a text
// layer are readable. It never waits for a model run.
func (e *EIFDoclingEngine) ImageTextAvailable() bool { return e.IsAvailable() }

func (e *EIFDoclingEngine) IsAvailable() bool {
	if e == nil {
		return false
	}
	return e.hybridUsable() || e.vlmStatus()
}

// vlmUsable reports whether the VLM is loaded or can still be loaded on demand:
// not switched off with GLEANN_DOCLING_VLM=0, a model file resolved and present,
// and no earlier load failure.
func (e *EIFDoclingEngine) vlmUsable() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vlmUsableLocked()
}

// vlmStatus is vlmUsable for status reporting: it never waits. A model run
// holds e.mu for its whole duration (and means the model is loaded), so when
// the lock is taken the answer is "usable".
func (e *EIFDoclingEngine) vlmStatus() bool {
	if !e.mu.TryLock() {
		return true
	}
	defer e.mu.Unlock()
	return e.vlmUsableLocked()
}

func (e *EIFDoclingEngine) vlmUsableLocked() bool {
	if e.loaded {
		return true
	}
	if e.vlmFailed || envExplicitlyDisabled("GLEANN_DOCLING_VLM") || e.modelPath == "" {
		return false
	}
	_, err := os.Stat(e.modelPath)
	return err == nil
}

func (e *EIFDoclingEngine) BackendName() string {
	return "docling-eif"
}

func (e *EIFDoclingEngine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hybridUnloaded = false
	if e.loaded {
		C.eif_llm_free(&e.llm)
		e.loaded = false
	}
	if e.hybrid != nil {
		err := e.hybrid.Close()
		e.hybrid = nil
		return err
	}
	return nil
}

// UnloadIdle releases loaded VLM weights and ONNX page-parser sessions when
// the server has been idle, returning freed pages to the OS. The next
// EnsureReady call reloads the ONNX parser on demand. Returns true if anything
// was unloaded.
func (e *EIFDoclingEngine) UnloadIdle() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	unloaded := false
	if e.loaded {
		C.eif_llm_free(&e.llm)
		e.loaded = false
		unloaded = true
	}
	if e.hybrid != nil {
		_ = e.hybrid.Close()
		e.hybrid = nil
		e.hybridUnloaded = true
		unloaded = true
	}
	if unloaded {
		debug.FreeOSMemory()
		// That reaches the Go heap only. The closed ONNX sessions freed their
		// memory into the C heap, and glibc keeps more of it with every unload.
		C.docling_trim_heap()
	}
	return unloaded
}

// EnsureReady reloads the ONNX page parser if UnloadIdle previously released it.
func (e *EIFDoclingEngine) EnsureReady() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.hybridUnloaded && e.hybrid == nil {
		e.hybridUnloaded = false
		e.initHybridWith(e.vlmUsableLocked)
	}
}

// Convert processes an input file (PDF, image, or text) to Markdown. Size
// limits on untrusted input are checked first, and failures are tagged with
// ErrCorruptInput, ErrBackendUnavailable or ErrTooLarge when the cause is known.
func (e *EIFDoclingEngine) Convert(ctx context.Context, filePath string) (string, int, error) {
	if err := preflight(filePath); err != nil {
		return "", 0, err
	}
	ctx, _ = budgetFrom(ctx)              // one output budget for the whole conversion
	ctx = docparser.WithConversation(ctx) // see WithConversation: one probe per conversation while the server is down
	md, pages, err := e.convert(ctx, filePath)
	if err != nil {
		err = e.explainOutage(err)
		// A child that died because the request was cancelled (client gone,
		// shutdown) or timed out is not damaged input: keep the context error
		// in the chain so the server answers 503/504, not 422 or 500.
		if cerr := ctx.Err(); cerr != nil && !errors.Is(err, cerr) {
			return "", 0, fmt.Errorf("%w: %w", cerr, err)
		}
		return "", 0, classifyError(err)
	}
	return md, pages, nil
}

// anyDocResult charges the Markdown of a finished anydoc run to the budget.
func anyDocResult(ob *outBudget, md string, err error) (string, int, error) {
	if err != nil {
		return "", 0, fmt.Errorf("conversion failed: %w", err)
	}
	if err := chargeText(ob, md); err != nil {
		return "", 0, err
	}
	return md, 1, nil
}

func (e *EIFDoclingEngine) convert(ctx context.Context, filePath string) (string, int, error) {
	ext := strings.ToLower(filepath.Ext(filePath))
	_, ob := budgetFrom(ctx)

	// .xls: read natively; LibreOffice is only the fallback for files the native reader rejects.
	var xlsErr error
	if ext == ".xls" {
		if md, sheets, err := extractXLS(ob, filePath); err == nil && md != "" {
			return md, sheets, nil
		} else if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrCorruptInput) {
			return "", 0, err
		} else if err != nil {
			log.Printf("[docling-eif] native .xls reader failed (%v), trying LibreOffice", err)
			xlsErr = err
		}
	}

	// Legacy binary Office: convert to OOXML, then recurse into the native extractors.
	if _, legacy := legacyTarget[ext]; legacy {
		converted, cleanup, err := convertWithSoffice(ctx, filePath)
		if errors.Is(err, ErrBackendUnavailable) { // no LibreOffice
			if md, aerr := convertAnyDoc(ctx, filePath); !errors.Is(aerr, errAnyDocNotAvailable) {
				return anyDocResult(ob, md, aerr)
			}
			if errors.Is(xlsErr, errXLSUnreadable) {
				return "", 0, fmt.Errorf("%w: %w", ErrCorruptInput, xlsErr)
			}
		}
		if err != nil {
			return "", 0, err
		}
		defer cleanup()
		return e.Convert(ctx, converted)
	}

	// Plain text / Markdown / CSV / DOCX
	switch ext {
	case ".txt", ".md", ".csv", ".json":
		b, err := os.ReadFile(filePath)
		if err != nil {
			return "", 0, err
		}
		text := decodeText(b, "")
		if err := ob.take(len(text)); err != nil {
			return "", 0, err
		}
		return text, 1, nil
	case ".odt", ".ods", ".odp", ".rtf":
		// anydoc goes first: it is much faster, and LibreOffice replaces date
		// fields with the current date.
		md, err := convertAnyDoc(ctx, filePath)
		if !errors.Is(err, errAnyDocNotAvailable) {
			return anyDocResult(ob, md, err)
		}
		converted, cleanup, err := convertWithSoffice(ctx, filePath)
		if err != nil {
			return "", 0, err
		}
		defer cleanup()
		return e.Convert(ctx, converted)
	case ".docx":
		if md, err := convertInstalledAnyDoc(ctx, filePath); err == nil && md != "" {
			if err := chargeText(ob, md); err != nil {
				return "", 0, err
			}
			md, err := e.appendEmbeddedImageText(ctx, md, filePath, "word/media")
			return md, 1, err
		}
		md, err := extractDocx(ob, filePath)
		if err != nil {
			return "", 0, err
		}
		md, err = e.appendEmbeddedImageText(ctx, md, filePath, "word/media")
		return md, 1, err
	case ".pptx":
		if md, err := convertInstalledAnyDoc(ctx, filePath); err == nil && md != "" {
			if err := chargeText(ob, md); err != nil {
				return "", 0, err
			}
			md, err := e.appendEmbeddedImageText(ctx, md, filePath, "ppt/media")
			return md, 1, err
		}
		md, pages, err := extractPPTX(ob, filePath)
		if err != nil {
			return "", 0, err
		}
		md, err = e.appendEmbeddedImageText(ctx, md, filePath, "ppt/media")
		return md, pages, err
	case ".xlsx":
		if md, err := convertInstalledAnyDoc(ctx, filePath); err == nil && md != "" {
			if err := chargeText(ob, md); err != nil {
				return "", 0, err
			}
			return md, 1, nil
		}
		md, sheets, err := extractXLSX(ob, filePath)
		if err != nil {
			return "", 0, err
		}
		return md, sheets, nil
	case ".html", ".htm":
		md, err := extractHTMLFile(ob, filePath)
		if err != nil {
			return "", 0, err
		}
		return md, 1, nil
	case ".epub":
		md, chapters, err := extractEPUB(ob, filePath)
		if err != nil {
			return "", 0, err
		}
		return md, chapters, nil
	}

	// TIFF / BMP / WebP: decode in Go, read as PNG.
	if extraImageExts[ext] {
		return e.convertRaster(ctx, filePath)
	}

	// Images: PNG, JPG, JPEG
	switch ext {
	case ".png", ".jpg", ".jpeg":
		md, err := e.convertPage(ctx, filePath)
		if err != nil {
			return "", 0, pageFailure(err, "OCR failed on "+filepath.Base(filePath))
		}
		if err := chargeText(ob, md); err != nil {
			return "", 0, err
		}
		return md, 1, nil
	}

	// PDF
	if ext == ".pdf" {
		return e.convertPDF(ctx, filePath)
	}

	return "", 0, fmt.Errorf("unsupported file extension: %s", ext)
}

// configureThreads caps the OpenMP team size. The runtime's static scheduling
// and spin barriers degrade badly when all logical cores are used on a busy or
// hybrid (P/E core) machine: a 6s page took 270s with 20 threads under load.
// OMP_NUM_THREADS or GLEANN_DOCLING_THREADS override the default of NumCPU/2.
func configureThreads() {
	if os.Getenv("OMP_NUM_THREADS") != "" && os.Getenv("GLEANN_DOCLING_THREADS") == "" {
		return
	}
	C.docling_set_threads(C.int(threadBudget()))
}

// threadBudget is the OpenMP team size used for the VLM (see configureThreads).
func threadBudget() int {
	n := runtime.NumCPU() / 2
	if v, err := strconv.Atoi(os.Getenv("OMP_NUM_THREADS")); err == nil && v > 0 && os.Getenv("GLEANN_DOCLING_THREADS") == "" {
		n = v
	}
	if v, err := strconv.Atoi(os.Getenv("GLEANN_DOCLING_THREADS")); err == nil && v > 0 {
		n = v
	}
	if n < 4 {
		n = 4
	}
	return n
}

// pipelineThreads splits the thread budget between the vision encoder of the next page and the decoder of
// the current page. Decoding scales poorly past a few threads, the ViT is compute bound (measured on a
// 20-core ARM: 14 / 6 of 20 threads gave 1.33x on 3 pages over running the pages one after another).
func pipelineThreads(budget int) (vit, dec int) {
	dec = budget * 3 / 10
	if dec < 2 {
		dec = 2
	}
	vit = budget - dec
	if vit < 2 {
		vit = 2
	}
	return vit, dec
}

// pipelineEnabled: GLEANN_DOCLING_PIPELINE=0 turns page pipelining off.
func pipelineEnabled() bool { return os.Getenv("GLEANN_DOCLING_PIPELINE") != "0" }

func repetitionPenalty() float64 {
	if v, err := strconv.ParseFloat(os.Getenv("GLEANN_DOCLING_REP_PENALTY"), 64); err == nil && v > 0 {
		return v
	}
	return 1.0
}

func (e *EIFDoclingEngine) convertImage(imagePath string) (string, error) {
	raw, err := e.runVision(imagePath, "Convert this page to docling.")
	if err != nil {
		return "", err
	}
	return parser.DocTagsToMarkdown(raw), nil
}

// runVision runs the VLM on an image file with the given prompt and returns the
// raw DocTags it generated.
func (e *EIFDoclingEngine) runVision(imagePath, prompt string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := e.ensureLoadedLocked(); err != nil {
		return "", err
	}

	cImg := C.CString(imagePath)
	defer C.free(unsafe.Pointer(cImg))

	cPrompt := C.CString(prompt)
	defer C.free(unsafe.Pointer(cPrompt))

	cRes := C.c_run_docling_vision(&e.llm, cImg, cPrompt, 1024, C.float(repetitionPenalty()), C.int(threadBudget()))
	if cRes == nil {
		return "", fmt.Errorf("vision inference returned null")
	}
	defer C.free(unsafe.Pointer(cRes))

	rawDocTags := cleanVLMText(C.GoString(cRes))
	if os.Getenv("GLEANN_DOCLING_DEBUG") == "1" {
		log.Printf("[docling-eif] raw doctags (%d bytes) for %s:\n%s", len(rawDocTags), imagePath, rawDocTags)
	}
	return rawDocTags, nil
}

// defaultVLMPageBudget is how many scanned pages of one document the VLM reads
// before the faster ONNX parser (when installed) takes the rest. It is 0: on a
// 4-page scanned English paper the ONNX parser recovered 99% of the words in
// ~3 s/page while the VLM looped and returned almost nothing in ~30 s/page, so
// the VLM only runs when the ONNX parser is missing or the budget is raised
// with GLEANN_DOCLING_VLM_MAX_PAGES.
const defaultVLMPageBudget = 0

func vlmPageBudget() int {
	if v, err := strconv.Atoi(os.Getenv("GLEANN_DOCLING_VLM_MAX_PAGES")); err == nil && v >= 0 {
		return v
	}
	return defaultVLMPageBudget
}

// vlmEnabled reports whether the slow Docling VLM may be used. It is opt-in:
// ~10-17s/page on CPU and unreliable output on Turkish and dense pages, so by
// default only the text layer and the native Office extractors are used.
func vlmEnabled() bool {
	return envTrue("GLEANN_DOCLING_VLM") || envTrue("GLEANN_DOCLING_FORCE_VLM")
}

func envExplicitlyDisabled(name string) bool {
	switch strings.ToLower(os.Getenv(name)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

func envTrue(name string) bool {
	switch strings.ToLower(os.Getenv(name)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// pdfPageTexts returns the text layer of every page (pdftotext separates pages
// with a form feed).
func pdfPageTexts(ctx context.Context, pdfPath string) ([]string, error) {
	// Twice the Markdown cap: page text is trimmed before it is charged.
	out, err := runLimitedFor(ctx, pdfTextTimeout, 2*MaxMarkdownBytes(), "pdftotext", pdfPath, "-")
	if errors.Is(err, errPopplerOutput) {
		return nil, fmt.Errorf("%w: the text layer of the PDF: %w", ErrTooLarge, err)
	}
	if err != nil {
		return nil, err
	}
	pages := strings.Split(string(out), "\f")
	if n := len(pages); n > 1 && strings.TrimSpace(pages[n-1]) == "" {
		pages = pages[:n-1] // trailing separator after the last page
	}
	return pages, nil
}

// errPDFRestricted marks a PDF whose permissions forbid text extraction
// (pdftotext exit 3). It is also an ErrCorruptInput, but OCR can still read the
// rendered pages, so the caller falls back to it when it is available.
var errPDFRestricted = errors.New("the PDF is encrypted or does not allow text extraction")

// pdfParseError reports a PDF that pdftotext itself refuses to parse as
// ErrCorruptInput. pdftotext exits 1 when the file cannot be opened or parsed
// and 3 when its permissions forbid extraction. Exit 1 only counts as damaged
// input when the spooled file exists and is readable: otherwise the failure is
// the server's (a 500 without any path). A cancelled or timed-out context, a
// missing binary and a child killed by a signal return nil and keep their own
// classification. Messages name no path.
func pdfParseError(ctx context.Context, pdfPath string, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return nil
	}
	switch exitErr.ExitCode() {
	case 1:
		f, oerr := os.Open(pdfPath)
		if oerr != nil {
			return errors.New("cannot read the uploaded PDF on the server")
		}
		_ = f.Close()
		return fmt.Errorf("%w: the PDF is damaged or needs a password and cannot be read (pdftotext exit 1)", ErrCorruptInput)
	case 3:
		return fmt.Errorf("%w: %w (pdftotext exit 3)", ErrCorruptInput, errPDFRestricted)
	}
	return nil
}

func nonSpaceChars(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// renderError classifies a failed pdftoppm run. A cancelled request keeps its
// context error and a missing binary is a missing backend. Otherwise stderr
// comes before the exit code, which poppler does not keep to its manual: a
// write failure ("Could not write image", a full disk) exits 1 like a PDF that
// cannot be opened, and is the service's. Exit 1 without such a message (the
// PDF cannot be opened or parsed) and 3 (permissions) are the document's; a
// killed child, an output file that cannot be opened (2), a bad page range (99)
// and anything else are the service's.
func renderError(ctx context.Context, err error, stderr string) error {
	var exitErr *exec.ExitError
	low := strings.ToLower(stderr)
	if m := strings.TrimSpace(stderr); m != "" {
		if len(m) > 200 {
			m = m[:200]
		}
		err = fmt.Errorf("%w (%s)", err, strings.NewReplacer("\n", " ", "\r", " ").Replace(m))
	}
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("pdf rendering failed: %w: %w", ctx.Err(), err)
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("pdf rendering failed: %w: %w", ErrBackendUnavailable, err)
	case writeFailure(low):
		return fmt.Errorf("pdf rendering failed: %w: %w", ErrInternal, err)
	case errors.As(err, &exitErr) && (exitErr.ExitCode() == 1 || exitErr.ExitCode() == 3):
		return fmt.Errorf("pdf rendering failed: %w: %w", ErrCorruptInput, err)
	}
	return fmt.Errorf("pdf rendering failed: %w: %w", ErrInternal, err)
}

// writeFailure reports a pdftoppm message about the output side.
func writeFailure(lowerStderr string) bool {
	for _, m := range []string{"could not write", "couldn't write", "no space", "disk full", "disk quota", "read-only file system", "permission denied", "input/output error"} {
		if strings.Contains(lowerStderr, m) {
			return true
		}
	}
	return false
}

// renderPDFPagesDPI rasterizes pages first..last (1-based, 0 = all) at dpi and
// returns the PNG paths in page order plus a cleanup func.
func renderPDFPagesDPI(ctx context.Context, pdfPath string, first, last, dpi int) ([]string, func(), error) {
	tmpDir, err := os.MkdirTemp(TempDir(), "gleann_docling_pdf_*")
	if err != nil {
		return nil, func() {}, fmt.Errorf("%w: creating a directory for the page images: %w", ErrInternal, err)
	}
	cleanup := func() { os.RemoveAll(tmpDir) }

	// TIFF, not PNG: poppler's PNG writer (zlib) took 5.8 s for one 150 dpi A4 page on a Cortex-A65 core, the TIFF
	// 0.4 s; the page images are temporary and read back here (golang.org/x/image/tiff is registered in images.go).
	args := []string{"-tiff", "-r", strconv.Itoa(dpi)}
	if first > 0 {
		args = append(args, "-f", strconv.Itoa(first), "-l", strconv.Itoa(last))
	}
	args = append(args, pdfPath, filepath.Join(tmpDir, "page"))
	if err := checkRenderSize(ctx, pdfPath, max(first, 1), max(last, first, 1), dpi); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	timeout := renderTimeout * time.Duration(max(last-first, 0)+1)
	if first <= 0 {
		timeout = renderPages * renderTimeout // all pages, their number unknown
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pdftoppm", args...)
	cmd.WaitDelay = childWaitDelay
	cmd.Env = popplerEnv()
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		cleanup()
		return nil, func() {}, renderError(ctx, err, stderr.String())
	}

	matches, _ := filepath.Glob(filepath.Join(tmpDir, "page-*.tif"))
	if len(matches) == 0 {
		cleanup()
		return nil, func() {}, fmt.Errorf("%w: pdftoppm rendered no page image", ErrPageUnreadable)
	}
	sort.Slice(matches, func(i, j int) bool { return extractPageNumber(matches[i]) < extractPageNumber(matches[j]) })
	// A page with a huge MediaBox renders to a huge image; refuse it before any decoder allocates for it.
	for _, m := range matches {
		if err := checkImageFile(m); err != nil {
			cleanup()
			if errors.Is(err, ErrTooLarge) {
				return nil, func() {}, err
			}
			// pdftoppm wrote this file, the client did not: an empty or cut
			// image is a write that failed (a full disk exits 0 sometimes). The
			// cause is kept as text so it does not make the error corrupt input.
			return nil, func() {}, fmt.Errorf("%w: pdftoppm wrote a page image that cannot be read: %v", ErrInternal, err)
		}
	}
	return matches, cleanup, nil
}

// blankCheckDPI is enough to see that something is drawn on a page.
const blankCheckDPI = 36

// pdfIsBlank reports whether every page renders to a single colour, so that
// there is nothing to read. Text drawn as outlines is neither text nor a
// picture to poppler, hence the look at the page itself. Without pdftoppm, or on
// any error, the answer is no.
func pdfIsBlank(ctx context.Context, pdfPath string, pages int) bool {
	for first := 1; first <= pages; first += renderPages {
		imgs, cleanup, err := renderPDFPagesDPI(ctx, pdfPath, first, min(first+renderPages-1, pages), blankCheckDPI)
		if err != nil {
			return false
		}
		blank := true
		for _, path := range imgs {
			img, err := decodeImage(path)
			if blank = err == nil && oneColour(img); !blank {
				break
			}
		}
		cleanup()
		if !blank {
			return false
		}
	}
	return pages > 0
}

func oneColour(img image.Image) bool {
	b := img.Bounds()
	if b.Empty() {
		return false
	}
	r0, g0, b0, _ := img.At(b.Min.X, b.Min.Y).RGBA()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := img.At(x, y).RGBA(); r != r0 || g != g0 || bl != b0 {
				return false
			}
		}
	}
	return true
}

// convertPDF routes every page on its own:
//
//   - digital page (text layer): pdftotext is exact and takes milliseconds, but
//     it flattens tables into one cell per line. When the ONNX parser is
//     installed the page is rendered and its layout checked; a page with a
//     table is rebuilt from the layout blocks (tables as Markdown), any other
//     page keeps the pdftotext text.
//   - scanned page (no text layer): the Granite-Docling VLM reads it, up to
//     the per-document page budget; after that, or when the VLM is not
//     available, the ONNX OCR parser does.
//
// A scanned page that nothing can read is skipped with a warning.
func (e *EIFDoclingEngine) convertPDF(ctx context.Context, pdfPath string) (string, int, error) {
	_, ob := budgetFrom(ctx)
	force := envTrue("GLEANN_DOCLING_FORCE_VLM")

	pages, err := pdfPageTexts(ctx, pdfPath)
	if errors.Is(err, ErrTooLarge) || errors.Is(err, context.DeadlineExceeded) {
		return "", 0, err
	}
	if err != nil {
		if cerr := pdfParseError(ctx, pdfPath, err); cerr != nil {
			// A copy-restricted PDF can still be read by OCR/VLM from its
			// rendered pages; everything else is final.
			if errors.Is(cerr, errPDFRestricted) && e.canReadScanned() {
				return e.convertPDFAllVLM(ctx, pdfPath)
			}
			return "", 0, cerr
		}
		log.Printf("[docling-eif] pdftotext failed (%v)", err)
		pages = nil
	}

	if pages == nil || force {
		// No usable text layer information (or forced): rasterize everything.
		return e.convertPDFAllVLM(ctx, pdfPath)
	}

	mac := misreadMac(pages)
	if mac {
		for i := range pages {
			pages[i] = macRoman.Replace(pages[i])
		}
	}

	// Which pages are scans: by what covers the page, not by a character count.
	scanned := pdfScannedPages(ctx, pdfPath, pages)
	// A page with thin text and a picture that nothing can read keeps its text.
	readable := e.canReadScanned()
	needsOCR := func(i int) bool {
		return scanned[i] && (readable || nonSpaceChars(pages[i]) == 0)
	}
	result := make([]string, len(pages))
	var skipped []int
	vlmPages, budget := 0, vlmPageBudget()
	done := make([]bool, len(pages))
	if e.hybrid == nil && e.vlmUsable() {
		// VLM only: render the scanned pages, then pipeline them through the model,
		// a batch at a time so that only its page images are on disk.
		var todo []int
		for i := range pages {
			if needsOCR(i) {
				todo = append(todo, i)
			}
		}
		for len(todo) > 1 {
			batch := todo[:min(renderPages, len(todo))]
			todo = todo[len(batch):]
			if err := e.readPagesVLM(ctx, pdfPath, batch, func(idx int, md string) error {
				done[idx] = true
				md = mergeLayer(pages[idx], md)
				result[idx] = md
				return chargeText(ob, md)
			}); err != nil {
				return "", 0, err
			}
		}
	}
	// Digital pages: the page parser only adds tables rebuilt from the layout and the text of pictures, so a page
	// without a picture and without table-like text keeps its exact pdftotext text and is not rendered
	// (GLEANN_DOCLING_LAYOUT_ALL_PAGES=1: every digital page, as before).
	layoutPage := func(int) bool { return true }
	if e.hybrid != nil && e.tesseractReader() == nil && !envTrue(envLayoutAll) {
		pictures := pdfPicturePages(ctx, pdfPath, len(pages))
		layoutPage = func(i int) bool { return pictures[i+1] || looksTabular(pages[i]) }
	}
	for i, t := range pages {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		if done[i] {
			continue
		}
		if !needsOCR(i) {
			text := strings.TrimSpace(t)
			if layoutPage(i) {
				text = e.readDigitalPage(ctx, pdfPath, i+1, text, mac)
			}
			page := promoteNumberedHeadings(text)
			if err := chargeText(ob, page); err != nil {
				return "", 0, err
			}
			result[i] = page
			continue
		}
		if !e.canReadScanned() {
			skipped = append(skipped, i)
			continue
		}
		imgs, cleanup, err := renderPDFPagesDPI(ctx, pdfPath, i+1, i+1, e.pageDPI())
		if err != nil {
			log.Printf("[docling-eif] warning: page %d: %v", i+1, err)
			return "", 0, pageFailure(err, fmt.Sprintf("page %d of %s could not be rendered", i+1, filepath.Base(pdfPath)))
		}
		md, usedVLM, err := e.readScanned(ctx, imgs[0], vlmPages < budget || e.hybrid == nil)
		cleanup()
		if fatalOCR(err) {
			return "", 0, err
		}
		if usedVLM {
			vlmPages++
		}
		if err != nil {
			log.Printf("[docling-eif] warning: failed page %d: %v", i+1, err)
			return "", 0, pageFailure(err, fmt.Sprintf("OCR failed on page %d of %s", i+1, filepath.Base(pdfPath)))
		}
		md = mergeLayer(t, md)
		if err := chargeText(ob, md); err != nil {
			return "", 0, err
		}
		result[i] = md
	}
	if len(skipped) > 0 {
		log.Printf("[docling-eif] %s: %d of %d page(s) have no text layer and were skipped (no OCR/VLM available; set GLEANN_DOCLING_ONNX=1 or GLEANN_DOCLING_VLM=1)", filepath.Base(pdfPath), len(skipped), len(pages))
	}

	// The page numbers before the blank pages are dropped (gleann's X-Gleann-Page-Marks).
	if err := markPages(ctx, ob, result, func(i int) int { return i + 1 }); err != nil {
		return "", 0, err
	}
	var kept []string
	for _, r := range result {
		if strings.TrimSpace(r) != "" {
			kept = append(kept, r)
		}
	}
	if len(kept) == 0 && e.canReadScanned() {
		// A reader exists, so "no OCR available" would be wrong: a page that
		// failed has ended the conversion above, so the pages simply hold no text.
		return "", len(pages), nil
	}
	if len(kept) == 0 && pdfIsBlank(ctx, pdfPath, len(pages)) {
		return "", len(pages), nil // nothing for an OCR to read either
	}
	if len(kept) == 0 {
		return "", 0, fmt.Errorf("%w: no extractable text in %s: scanned PDF and no OCR/VLM available (set GLEANN_DOCLING_ONNX=1 or GLEANN_DOCLING_VLM=1)", ErrBackendUnavailable, filepath.Base(pdfPath))
	}
	joined, err := joinBudgeted(ob, kept, "\n\n")
	if err != nil {
		return "", 0, err
	}
	return joined, len(pages), nil
}

// readPagesVLM renders the given pages (0-based) and reads them with the VLM,
// handing each result to keep. A page that cannot be rendered is left to the
// caller, which renders and reports it on its own.
func (e *EIFDoclingEngine) readPagesVLM(ctx context.Context, pdfPath string, pages []int, keep func(idx int, md string) error) error {
	var imgs []string
	var pageIdx []int
	for _, i := range pages {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r, cleanup, err := renderPDFPagesDPI(ctx, pdfPath, i+1, i+1, e.pageDPI())
		if err != nil {
			log.Printf("[docling-eif] warning: page %d: %v", i+1, err)
			continue
		}
		defer cleanup()
		imgs = append(imgs, r[0])
		pageIdx = append(pageIdx, i)
	}
	mds, errs := e.convertImagesVLM(ctx, imgs)
	for k, idx := range pageIdx {
		if errs[k] != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("[docling-eif] warning: failed page %d: %v", idx+1, errs[k])
			return pageFailure(errs[k], fmt.Sprintf("OCR failed on page %d of %s", idx+1, filepath.Base(pdfPath)))
		}
		if err := keep(idx, mds[k]); err != nil {
			return err
		}
	}
	return nil
}

// pdfPicturePages returns the pages (1-based) that have a picture, from pdfimages -list. An image object drawn on
// more than half of the pages of a longer document (a logo, a page border) does not count, nor do images under
// 64 px a side (icons, rules), masks or stencils. On an error every page counts as having a picture, as before.
func pdfPicturePages(ctx context.Context, pdfPath string, numPages int) map[int]bool {
	out, err := runLimited(ctx, imagesListLimit, "pdfimages", "-list", "-f", "1", "-l", strconv.Itoa(numPages), pdfPath)
	if err != nil {
		all := make(map[int]bool, numPages)
		for p := 1; p <= numPages; p++ {
			all[p] = true
		}
		return all
	}
	return picturePagesFromList(string(out), numPages)
}

// picturePagesFromList parses pdfimages -list output (see pdfPicturePages). The columns are
//
//	page num type width height color comp bpc enc interp object ID x-ppi y-ppi size ratio
//
// and an inline image has "[inline]" in place of "object ID" (it is never shared between pages).
func picturePagesFromList(list string, numPages int) map[int]bool {
	type img struct {
		page int
		obj  string
	}
	var imgs []img
	pagesOf := map[string]map[int]bool{}
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		if len(f) < 13 || f[2] != "image" {
			continue
		}
		page, err1 := strconv.Atoi(f[0])
		w, err2 := strconv.Atoi(f[3])
		h, err3 := strconv.Atoi(f[4])
		if err1 != nil || err2 != nil || err3 != nil || w < 64 || h < 64 {
			continue
		}
		obj := f[10] + " " + f[11]
		if f[10] == "[inline]" {
			obj = "inline " + f[0] + " " + f[1]
		}
		imgs = append(imgs, img{page, obj})
		if pagesOf[obj] == nil {
			pagesOf[obj] = map[int]bool{}
		}
		pagesOf[obj][page] = true
	}
	out := map[int]bool{}
	for _, im := range imgs {
		if numPages > 4 && len(pagesOf[im.obj])*2 > numPages {
			continue // repeated on most pages: furniture
		}
		out[im.page] = true
	}
	return out
}

// looksTabular reports whether a page's pdftotext text (reading order: a table comes out one cell per line) is
// likely to hold a table: either at least 10 short lines (up to 3 words) that carry a digit making up a third of
// the page, or a contiguous run of at least 9 short lines (up to 4 words, e.g. a 3x3 text table flattened to one
// cell per line).
func looksTabular(text string) bool {
	nonEmpty, digitCells, shortRun, maxShortRun := 0, 0, 0, 0
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		nonEmpty++
		words := len(strings.Fields(ln))
		if words <= 3 && strings.IndexFunc(ln, unicode.IsDigit) >= 0 {
			digitCells++
		}
		if words <= 4 {
			shortRun++
			if shortRun > maxShortRun {
				maxShortRun = shortRun
			}
		} else {
			shortRun = 0
		}
	}
	return (digitCells >= 10 && digitCells*3 >= nonEmpty) || maxShortRun >= 9
}

// readDigitalPage returns the Markdown of a page that has a text layer. The
// text is always the exact pdftotext text. With the ONNX parser installed the
// layout model also looks for tables; each one is rebuilt as a Markdown table
// from the positions of its text-layer words (no OCR, so no recognition
// errors) and spliced into the page at its place. Any failure keeps the plain text.
// mac: the words need fixMac, as text got already.
func (e *EIFDoclingEngine) readDigitalPage(ctx context.Context, pdfPath string, page int, text string, mac bool) string {
	if e.hybrid == nil || e.tesseractReader() != nil { // Tesseract finds no tables: skip the render
		return text
	}
	imgs, cleanup, err := renderPDFPagesDPI(ctx, pdfPath, page, page, e.pageDPI())
	if err != nil {
		return text
	}
	defer cleanup()
	img, err := decodeImage(imgs[0])
	if err != nil {
		return text
	}
	bp, bpErr := pdfPageBBox(ctx, pdfPath, page)
	if mac {
		bp.fixMac()
	}
	scale := 0.0
	if bpErr == nil && bp.Width > 0 {
		scale = bboxScale(bp, img.Bounds())
	}
	md := text
	if lr, ok := e.hybrid.(layerReader); ok && scale > 0 {
		if err := lr.ReadWithLayer(ctx, img, layerWords(bp, scale)); err != nil {
			e.noteTableFailure(err)
			return text
		}
	}
	if tables, err := e.hybrid.TableBoxes(ctx, img); err != nil {
		e.noteTableFailure(err)
		return text // the layout is unusable for this page: no picture text either
	} else if len(tables) > 0 && scale > 0 {
		if spliced, ok := spliceTables(bp, scale, tables); ok {
			md = spliced
		}
	}
	// What is drawn rather than written (chart labels and values, screenshots, pictures of tables, scanned
	// inserts) is not in the text layer: read every layout region that holds no text-layer word with the OCR and
	// keep its text under the page, marked as picture text. GLEANN_DOCLING_FIGURE_TEXT=0 switches it off.
	if scale > 0 && !envExplicitlyDisabled(envFigure) {
		for _, t := range pictureTexts(ctx, e.hybrid, img, bp, scale, md) {
			md += "\n\n> Picture text: " + t
		}
	}
	return md
}

// pictureTexts reads the layout regions of a rendered digital page that contain no word of its text layer, and
// returns their OCR text, leaving out what the page text already has.
func pictureTexts(ctx context.Context, pp pageParser, img image.Image, bp bboxPage, scale float64, pageText string) []string {
	p, ok := pp.(regionReader)
	if !ok {
		return nil
	}
	blocks, err := p.LayoutBlocks(img)
	if err != nil {
		log.Printf("[docling-eif] picture text: layout: %v", err)
		return nil
	}
	b := img.Bounds()
	minArea := b.Dx() * b.Dy() / 5000 // skip specks (under 0.02% of the page; one line in a small picture is more)
	have := normSpace(pageText)
	var out []string
	for _, blk := range blocks {
		if ctx.Err() != nil {
			return out
		}
		r := blk.Rect
		if r.Dx()*r.Dy() < minArea || wordsInside(bp, r, scale) > 0 {
			continue
		}
		t, err := p.ReadRegion(ctx, img, r)
		if err != nil {
			log.Printf("[docling-eif] picture text: %v", err)
			continue
		}
		if t = strings.TrimSpace(t); t != "" && !strings.Contains(have, normSpace(t)) {
			out = append(out, t)
		}
	}
	return out
}

// wordsInside counts the text-layer words whose centre lies in r (image pixels; the words are in PDF points).
func wordsInside(bp bboxPage, r image.Rectangle, scale float64) int {
	n := 0
	for _, blk := range bp.Blocks {
		for _, ln := range blk.Lines {
			for _, w := range ln.Words {
				x, y := int((w.XMin+w.XMax)/2*scale), int((w.YMin+w.YMax)/2*scale)
				if image.Pt(x, y).In(r) {
					n++
				}
			}
		}
	}
	return n
}

func normSpace(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

func (e *EIFDoclingEngine) convertPDFAllVLM(ctx context.Context, pdfPath string) (string, int, error) {
	_, ob := budgetFrom(ctx)
	if !e.canReadScanned() {
		return "", 0, fmt.Errorf("%w: cannot read %s: no text layer available and neither OCR nor the VLM is available (set GLEANN_DOCLING_ONNX=1 or GLEANN_DOCLING_VLM=1)", ErrBackendUnavailable, filepath.Base(pdfPath))
	}

	// A few pages at a time, so that only their images are on disk. When the
	// page count is unknown all pages are rendered in one run.
	var pageMarkdowns []string
	total := pdfPageCount(ctx, pdfPath)
	for first := 1; first <= max(total, 1); first += renderPages {
		from, to := 0, 0
		if total > 0 {
			from, to = first, min(first+renderPages-1, total)
		}
		mds, err := e.readRenderedPages(ctx, ob, pdfPath, from, to)
		if err != nil {
			return "", 0, err
		}
		pageMarkdowns = append(pageMarkdowns, mds...)
	}
	if len(pageMarkdowns) == 0 {
		return "", 0, fmt.Errorf("no content extracted from pdf pages")
	}
	pages, sep := len(pageMarkdowns), "\n\n---\n\n"
	if PageMarksWanted(ctx) {
		// The page marks (readRenderedPages) separate the pages: a blank page has none and leaves no separator.
		var kept []string
		for _, md := range pageMarkdowns {
			if strings.TrimSpace(md) != "" {
				kept = append(kept, md)
			}
		}
		if len(kept) == 0 {
			return "", pages, nil
		}
		pageMarkdowns, sep = kept, "\n\n"
	}
	joined, err := joinBudgeted(ob, pageMarkdowns, sep)
	if err != nil {
		return "", 0, err
	}
	return joined, pages, nil
}

// readRenderedPages renders pages first..last (1-based, 0 = all) and reads each
// image with the page parser, or with the VLM when there is none.
func (e *EIFDoclingEngine) readRenderedPages(ctx context.Context, ob *outBudget, pdfPath string, first, last int) ([]string, error) {
	imgs, cleanup, err := renderPDFPagesDPI(ctx, pdfPath, first, last, e.pageDPI())
	if err != nil {
		return nil, err
	}
	defer cleanup()
	mds, errs := make([]string, len(imgs)), make([]error, len(imgs))
	if e.hybrid == nil {
		mds, errs = e.convertImagesVLM(ctx, imgs)
	}
	for i, img := range imgs {
		if e.hybrid != nil && ctx.Err() == nil {
			mds[i], errs[i] = e.convertPage(ctx, img)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errs[i] != nil {
			log.Printf("[docling-eif] warning: failed page %s: %v", img, errs[i])
			return nil, pageFailure(errs[i], fmt.Sprintf("OCR failed on page %d of %s", max(first, 1)+i, filepath.Base(pdfPath)))
		}
		if err := chargeText(ob, mds[i]); err != nil {
			return nil, err
		}
	}
	// The page's own number, from its image's name (gleann's X-Gleann-Page-Marks).
	pageNo := func(i int) int {
		if n := extractPageNumber(imgs[i]); n > 0 {
			return n
		}
		return max(first, 1) + i
	}
	if err := markPages(ctx, ob, mds, pageNo); err != nil {
		return nil, err
	}
	return mds, nil
}

func extractPageNumber(path string) int {
	base := filepath.Base(path)
	base = strings.TrimPrefix(base, "page-")
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".png"), ".tif")
	n, _ := strconv.Atoi(base)
	return n
}

func resolveModelPaths(modelPath, tokenizerPath string) (string, string) {
	if modelPath != "" {
		if _, err := os.Stat(modelPath); err == nil {
			if tokenizerPath == "" {
				tokCand := filepath.Join(filepath.Dir(modelPath), "tokenizer.bin")
				if _, err := os.Stat(tokCand); err == nil {
					tokenizerPath = tokCand
				}
			}
			return modelPath, tokenizerPath
		}
	}

	execPath, _ := os.Executable()
	execDir := filepath.Dir(execPath)

	// Only directories of the user or of the installation: a model from a shared
	// or relative path could be anybody's file.
	candidateDirs := []string{execDir, filepath.Join(execDir, "models")}
	if d := datadir.Path("models"); filepath.IsAbs(d) {
		candidateDirs = append(candidateDirs, datadir.Path("models", "granite-docling"), d)
	}

	if env := os.Getenv("GLEANN_DOCLING_MODEL"); env != "" {
		if _, err := os.Stat(env); err == nil {
			tokCand := filepath.Join(filepath.Dir(env), "tokenizer.bin")
			if tokenizerPath == "" {
				if _, err := os.Stat(tokCand); err == nil {
					tokenizerPath = tokCand
				}
			}
			return env, tokenizerPath
		}
		candidateDirs = append([]string{filepath.Dir(env)}, candidateDirs...)
	}

	for _, dir := range candidateDirs {
		if dir == "" {
			continue
		}
		// Check exact name first
		exact := filepath.Join(dir, "granite_docling_bitnet_dense.eifm")
		if _, err := os.Stat(exact); err == nil {
			tokCand := filepath.Join(dir, "tokenizer.bin")
			if tokenizerPath == "" {
				if _, err := os.Stat(tokCand); err == nil {
					tokenizerPath = tokCand
				}
			}
			return exact, tokenizerPath
		}
		// Check glob with date suffix e.g. granite_docling_bitnet_dense-*.eifm
		if matches, _ := filepath.Glob(filepath.Join(dir, "granite_docling_bitnet_dense*.eifm")); len(matches) > 0 {
			match := matches[len(matches)-1] // latest match
			tokCand := filepath.Join(dir, "tokenizer.bin")
			if tokenizerPath == "" {
				if _, err := os.Stat(tokCand); err == nil {
					tokenizerPath = tokCand
				}
			}
			return match, tokenizerPath
		}
	}

	return "", ""
}

// cleanVLMText drops invalid UTF-8 from the VLM output. The decoder occasionally emits a lone
// continuation byte or a truncated multi-byte sequence (mostly on Turkish diacritics); passed on
// unchanged, that breaks JSON encoding and strict UTF-8 consumers of the converted markdown.
func cleanVLMText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "")
}

func (e *EIFDoclingEngine) ensureLoadedLocked() error {
	if e.loaded {
		return nil
	}
	if !e.vlmUsableLocked() {
		return fmt.Errorf("image/scanned-page conversion needs OCR or the VLM, and neither is available (set GLEANN_DOCLING_ONNX=1 after `gleann-plugin-docs models download`, or GLEANN_DOCLING_VLM=1 with the VLM model installed)")
	}
	if err := e.loadModelLocked(); err != nil {
		e.vlmFailed = true
		return fmt.Errorf("%w: failed to lazy-load VLM: %w", ErrInternal, err)
	}
	return nil
}

type encodedPage struct {
	v  C.eif_llm_vision_input_t
	rc C.int
}

func (e *EIFDoclingEngine) encodePage(path string, threads int) *encodedPage {
	cImg := C.CString(path)
	defer C.free(unsafe.Pointer(cImg))
	p := &encodedPage{}
	p.rc = C.c_encode_page(&e.llm, cImg, C.int(threads), &p.v)
	return p
}

// convertImagesVLM converts page images with the VLM. With two or more pages it pipelines them: page i+1
// is encoded on another goroutine while page i is decoded. Results and errors are per page.
func (e *EIFDoclingEngine) convertImagesVLM(ctx context.Context, imgs []string) ([]string, []error) {
	out := make([]string, len(imgs))
	errs := make([]error, len(imgs))
	if len(imgs) < 2 || !pipelineEnabled() {
		for i, img := range imgs {
			if err := ctx.Err(); err != nil {
				errs[i] = err
				continue
			}
			out[i], errs[i] = e.convertImage(img)
		}
		return out, errs
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ensureLoadedLocked(); err != nil {
		for i := range errs {
			errs[i] = err
		}
		return out, errs
	}

	budget := threadBudget()
	vitThreads, decThreads := pipelineThreads(budget)
	prompt := C.CString("Convert this page to docling.")
	defer C.free(unsafe.Pointer(prompt))

	cur := e.encodePage(imgs[0], budget)
	for i := range imgs {
		var next chan *encodedPage
		if i+1 < len(imgs) && ctx.Err() == nil {
			next = make(chan *encodedPage, 1)
			go func(path string) { next <- e.encodePage(path, vitThreads) }(imgs[i+1])
		}
		threads := budget
		if next != nil {
			threads = decThreads
		}
		switch {
		case ctx.Err() != nil:
			errs[i] = ctx.Err()
		case cur.rc != 0:
			errs[i] = fmt.Errorf("vision encoding of %s failed (code %d)", filepath.Base(imgs[i]), int(cur.rc))
		default:
			cRes := C.c_generate_page(&e.llm, &cur.v, prompt, 1024, C.float(repetitionPenalty()), C.int(threads))
			if cRes == nil {
				errs[i] = fmt.Errorf("vision inference returned null")
			} else {
				raw := cleanVLMText(C.GoString(cRes))
				C.free(unsafe.Pointer(cRes))
				if os.Getenv("GLEANN_DOCLING_DEBUG") == "1" {
					log.Printf("[docling-eif] raw doctags (%d bytes) for %s:\n%s", len(raw), imgs[i], raw)
				}
				out[i] = parser.DocTagsToMarkdown(raw)
			}
		}
		if cur.rc == 0 {
			C.eif_llm_vision_input_free(&cur.v)
		}
		if next != nil {
			cur = <-next
		}
	}
	return out, errs
}
