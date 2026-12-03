// Package tesseract reads page images with the external Tesseract OCR
// command. It is pure Go: no cgo binding, only the `tesseract` executable on
// PATH (tesseract.exe on Windows) or at a configured path.
//
// A Runner satisfies the engine's page-parser interface, so scanned PDF pages
// and images go through it when the "tesseract" engine is selected. It
// returns plain text and finds no tables.
package tesseract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Environment variables the plugin reads (the config file's Env sets them).
const (
	LangsEnv = "GLEANN_TESSERACT_LANGS" // languages, e.g. "tur+eng"
	BinEnv   = "GLEANN_TESSERACT_BIN"   // path of the tesseract executable
)

const (
	// DefaultLangs is used when no language is set. "eng" ships with every
	// Tesseract package, so the default never fails for a missing language
	// file; set tur+eng (or similar) for other scripts.
	DefaultLangs = "eng"

	// DefaultTimeout bounds one tesseract run (one page).
	DefaultTimeout = 2 * time.Minute

	// DefaultMaxOutput bounds the text read from one run.
	DefaultMaxOutput = 16 << 20

	maxStderr = 4 << 10

	// waitDelay is how long Wait lets the pipes drain after the process was
	// killed, so a grandchild holding them cannot hang a request.
	waitDelay = 2 * time.Second
)

// ErrUnusable marks every failure that retrying another page cannot fix: the
// binary is missing, the language setting is invalid or its data is missing.
var ErrUnusable = errors.New("tesseract is not usable")

// ErrNotInstalled is returned when the executable cannot be found.
var ErrNotInstalled = fmt.Errorf("%w: tesseract executable not found", ErrUnusable)

// ErrOutputTooLarge is returned when a run prints more than the output limit.
var ErrOutputTooLarge = errors.New("tesseract output too large")

// InstallHint says how to install Tesseract on each platform.
const InstallHint = "install tesseract (Debian/Ubuntu: apt install tesseract-ocr tesseract-ocr-tur; " +
	"macOS: brew install tesseract tesseract-lang; Windows: winget install UB-Mannheim.TesseractOCR " +
	"or choco install tesseract), or set " + BinEnv + " to the executable"

var langsRE = regexp.MustCompile(`^[A-Za-z0-9_]+(\+[A-Za-z0-9_]+)*$`)

// ValidLangs checks a language list such as "eng" or "tur+eng". Only letters,
// digits, '_' and '+' as a separator are allowed: the value reaches the
// command line, so a leading '-' or any other character is refused.
func ValidLangs(s string) error {
	if len(s) > 128 || !langsRE.MatchString(s) {
		return fmt.Errorf("tesseract languages %q: use names joined by '+', characters A-Z a-z 0-9 _ only (for example tur+eng)", s)
	}
	return nil
}

// Options configure a Runner. The zero value takes the environment and defaults.
type Options struct {
	Bin       string        // executable; empty = $GLEANN_TESSERACT_BIN, then "tesseract" on PATH
	Langs     string        // empty = $GLEANN_TESSERACT_LANGS, then DefaultLangs
	Threads   int           // OpenMP threads for the child (OMP_THREAD_LIMIT); 0 = 1
	DPI       int           // resolution of the images, passed as --dpi when > 0
	Timeout   time.Duration // per run; 0 = DefaultTimeout
	MaxOutput int64         // bytes of text per run; 0 = DefaultMaxOutput
	TempDir   string        // where the page image is written; empty = os.TempDir
	LookPath  func(string) (string, error)
}

// Runner runs the tesseract command for one page at a time.
type Runner struct {
	opt     Options
	langs   string
	langErr error
}

// New returns a Runner. It never fails: an invalid language or a missing
// binary is reported by ParsePage, so the plugin still starts.
func New(opt Options) *Runner {
	r := &Runner{opt: opt, langs: opt.Langs}
	if r.langs == "" {
		r.langs = strings.TrimSpace(os.Getenv(LangsEnv))
	}
	if r.langs == "" {
		r.langs = DefaultLangs
	}
	r.langErr = ValidLangs(r.langs)
	if r.langErr != nil {
		r.langErr = fmt.Errorf("%w: %w", ErrUnusable, r.langErr)
	}
	if r.opt.Threads <= 0 {
		r.opt.Threads = 1
	}
	if r.opt.Timeout <= 0 {
		r.opt.Timeout = DefaultTimeout
	}
	if r.opt.MaxOutput <= 0 {
		r.opt.MaxOutput = DefaultMaxOutput
	}
	if r.opt.LookPath == nil {
		r.opt.LookPath = exec.LookPath
	}
	return r
}

// Langs returns the language list in use.
func (r *Runner) Langs() string { return r.langs }

// BinName is the executable to look for: bin, else $GLEANN_TESSERACT_BIN, else "tesseract".
func BinName(bin string) string {
	if bin != "" {
		return bin
	}
	if v := strings.TrimSpace(os.Getenv(BinEnv)); v != "" {
		return v
	}
	return "tesseract"
}

// Locate finds the executable the way a Runner with that bin setting would.
// The error wraps ErrNotInstalled and names the binary and how to install it.
func Locate(bin string) (string, error) { return locate(bin, exec.LookPath) }

func locate(bin string, look func(string) (string, error)) (string, error) {
	name := BinName(bin)
	p, err := look(name)
	if err != nil {
		return "", fmt.Errorf("%w (looked for %q): %s", ErrNotInstalled, name, InstallHint)
	}
	return p, nil
}

// Resolve finds the executable (see Locate).
func (r *Runner) Resolve() (string, error) { return locate(r.opt.Bin, r.opt.LookPath) }

// Available reports whether the runner can run now: valid languages and an
// executable that can be found.
func (r *Runner) Available() bool {
	if r == nil || r.langErr != nil {
		return false
	}
	_, err := r.Resolve()
	return err == nil
}

// Args returns the command-line arguments for an image file: the file,
// "stdout" for the text, the languages and, when known, the resolution.
func (r *Runner) Args(imagePath string) []string {
	args := []string{imagePath, "stdout", "-l", r.langs}
	if r.opt.DPI > 0 {
		args = append(args, "--dpi", strconv.Itoa(r.opt.DPI))
	}
	return args
}

// TableBoxes finds no tables: Tesseract is a text reader.
func (r *Runner) TableBoxes(context.Context, image.Image) ([]image.Rectangle, error) { return nil, nil }

// Close does nothing; there is no process or model to release.
func (r *Runner) Close() error { return nil }

// ParsePage writes the page to a temporary PNG, runs tesseract on it and
// returns the text. The run is bounded by the request's context, the
// per-page timeout and the output limit; cancelling kills the process.
func (r *Runner) ParsePage(ctx context.Context, img image.Image) (string, error) {
	if r.langErr != nil {
		return "", r.langErr
	}
	bin, err := r.Resolve()
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(r.opt.TempDir, "gleann_tess_*.png")
	if err != nil {
		return "", fmt.Errorf("tesseract: temp file: %w", err)
	}
	defer os.Remove(f.Name())
	if err := png.Encode(f, img); err != nil {
		f.Close()
		return "", fmt.Errorf("tesseract: encoding page: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("tesseract: temp file: %w", err)
	}
	return r.run(ctx, bin, f.Name())
}

// ParseFile reads an image file that already exists (a rendered PDF page),
// without decoding and re-encoding it. The caller has checked the image's size.
func (r *Runner) ParseFile(ctx context.Context, path string) (string, error) {
	if r.langErr != nil {
		return "", r.langErr
	}
	bin, err := r.Resolve()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path) // never starts with '-', so it cannot be read as an option
	if err != nil {
		return "", fmt.Errorf("tesseract: %w", err)
	}
	return r.run(ctx, bin, abs)
}

func (r *Runner) run(ctx context.Context, bin, imagePath string) (string, error) {
	rctx, cancel := context.WithTimeout(ctx, r.opt.Timeout)
	defer cancel()

	cmd := exec.CommandContext(rctx, bin, r.Args(imagePath)...)
	cmd.WaitDelay = waitDelay
	// Tesseract uses OpenMP on every core by default; keep each run to its
	// share unless the operator already set a limit.
	if _, ok := os.LookupEnv("OMP_THREAD_LIMIT"); !ok {
		cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT="+strconv.Itoa(r.opt.Threads))
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("tesseract: %w", err)
	}
	var stderr tail
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w (%q): %s", ErrNotInstalled, bin, InstallHint)
		}
		return "", fmt.Errorf("tesseract: starting %q: %v", bin, err)
	}
	limit := r.opt.MaxOutput
	out, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(out)) > limit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", fmt.Errorf("%w: more than %d bytes", ErrOutputTooLarge, limit)
	}
	waitErr := cmd.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr // the request is gone: report that, not the kill
	}
	if rctx.Err() != nil {
		return "", fmt.Errorf("tesseract timed out after %v: %w", r.opt.Timeout, context.DeadlineExceeded)
	}
	if waitErr != nil {
		msg := stderr.String()
		err := fmt.Errorf("tesseract failed (%v): %s", waitErr, msg)
		if strings.Contains(msg, "Failed loading language") || strings.Contains(msg, "Error opening data file") ||
			strings.Contains(msg, "Could not initialize tesseract") {
			err = fmt.Errorf("%w: language data for %q is missing (%s); install the matching tesseract language package", ErrUnusable, r.langs, msg)
		}
		return "", err
	}
	if readErr != nil {
		return "", fmt.Errorf("tesseract: reading output: %w", readErr)
	}
	return clean(out), nil
}

// clean turns Tesseract's output into Markdown-ready text: valid UTF-8, LF line
// ends, no form feeds, no leading or trailing blank space.
func clean(b []byte) string {
	s := strings.ToValidUTF8(string(b), "�")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\f", "")
	return strings.TrimSpace(s)
}

// tail keeps the first maxStderr bytes written to it and drops the rest.
type tail struct{ buf bytes.Buffer }

func (t *tail) Write(p []byte) (int, error) {
	if room := maxStderr - t.buf.Len(); room > 0 {
		t.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(t.buf.String()) }
