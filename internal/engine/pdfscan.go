package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Which PDF pages are scans.
//
// A character count cannot tell a scan from a text page: a scanned page with a
// stamped title, a header or a footer block has a short or partial text layer,
// and so has a real cover page or a short last page. Two things separate them:
// a scan is one (or a few strips of) raster image covering the page, and its
// text layer covers only a small part of it. A page is a scan when
//
//   - it has no text at all, or
//   - raster images cover at least scanCoverage of the page and either the text
//     blocks of its layer cover less than the cutoff (scanTextCoverage, 0.10 by
//     default) or their coverage is unknown (the listing failed, was cut or
//     timed out): the page is read rather than trusted.
//
// A page with no page-sized picture is never a scan, however short its text; if
// the picture coverage is unknown (pdfimages or pdfinfo failed), fewer than
// minPageTextChars characters mean a scan, the rule before this one, and the
// document logs it once. A scan that covers under half of its page (a receipt
// on A4) is not detected.
//
// Why 0.10: measured on pages that have a picture over half of them, stamps,
// headers, footers, page numbers and filled forms over a scanned background
// reach 0.036 at most (3x of that is the cutoff); real text pages over a
// background and searchable scans start at 0.007 and run on from there (a
// 500-page templated report measures 0.27 on every page, and OCR at about 5 s a
// page would take 41 minutes); a partial earlier OCR layer (class D) overlaps
// real pages up to 0.40, so no area cutoff can tell it from a page, and its layer
// is kept as it was before. Below the cutoff about 6% of real thin pages (a
// title, a divider, an index page) are read too, which is safe: the OCR text
// keeps every line of the layer (mergeLayer).
//
// The numbers come from pdfimages -list (pixels over the resolution they are
// drawn at; image, stencil and inline images count, masks do not), pdfinfo
// (page size) and pdftotext -bbox-layout (text blocks), all of poppler-utils,
// each with a time and an output limit.
const (
	// minPageTextChars is the fallback when nothing is known of a page's pictures.
	minPageTextChars = 20
	// scanCoverage is the share of the page area the raster images must cover.
	scanCoverage = 0.5
	// defaultScanTextCoverage is the default cutoff of the share of the page the
	// text blocks may cover on a scan.
	defaultScanTextCoverage = 0.10
	// ScanTextCoverageEnv overrides it (a float in (0,1); the config key is
	// scan_text_coverage).
	ScanTextCoverageEnv = "GLEANN_DOCS_SCAN_TEXT_COVERAGE"
	// blockChunkPages is the most pages one block listing covers, so that its
	// output stays far below the cap.
	blockChunkPages = 50
)

var scanCoverageWarn sync.Once

// scanTextCoverage is the text-block cutoff: GLEANN_DOCS_SCAN_TEXT_COVERAGE, a float
// in (0,1); anything else warns once and uses the default.
func scanTextCoverage() float64 {
	v, ok := os.LookupEnv(ScanTextCoverageEnv)
	if !ok || strings.TrimSpace(v) == "" {
		return defaultScanTextCoverage
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || !(f > 0 && f < 1) {
		scanCoverageWarn.Do(func() {
			log.Printf("[docling-eif] %s=%q is not a number between 0 and 1; using %v", ScanTextCoverageEnv, v, defaultScanTextCoverage)
		})
		return defaultScanTextCoverage
	}
	return f
}

// Limits of the poppler helpers, which run on untrusted PDFs: a 130 KB PDF can
// make pdfimages print hundreds of megabytes. Variables so tests can lower them.
var (
	popplerTimeout   = 30 * time.Second
	pdfTextTimeout   = 5 * time.Minute // the text layer of a whole document
	renderTimeout    = 2 * time.Minute // one page image
	imagesListLimit  = int64(4 << 20)
	pageInfoLimit    = int64(1 << 20)
	textBlocksLimit  = int64(32 << 20)
	errPopplerOutput = errors.New("output over its limit")
)

// popplerEnv is the environment of every poppler child: the C locale, so that
// the messages the engine reads (pdftoppm's stderr) are in English.
func popplerEnv() []string { return append(os.Environ(), "LC_ALL=C", "LANG=C") }

// runLimited runs a command with a deadline and reads at most limit bytes of
// its output; more kills it and is errPopplerOutput.
func runLimited(ctx context.Context, limit int64, name string, args ...string) ([]byte, error) {
	return runLimitedFor(ctx, popplerTimeout, limit, name, args...)
}

// runLimitedFor is runLimited with its own deadline.
func runLimitedFor(ctx context.Context, timeout time.Duration, limit int64, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = childWaitDelay
	cmd.Env = popplerEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(out)) > limit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("%s: %w (%d bytes)", name, errPopplerOutput, limit)
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", name, ctx.Err())
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, readErr
}

// pdfPageScanned reports, per page, whether the page needs OCR. pages are the
// pdftotext texts; imgCov and textCov the picture and text-block coverage per
// page, -1 or missing when unknown; cutoff is the text-block cutoff.
func pdfPageScanned(pages []string, imgCov, textCov []float64, cutoff float64) []bool {
	known := func(c []float64, i int) (float64, bool) {
		if i < len(c) && c[i] >= 0 {
			return c[i], true
		}
		return 0, false
	}
	scanned := make([]bool, len(pages))
	for i, t := range pages {
		n := nonSpaceChars(t)
		ic, iok := known(imgCov, i)
		tc, tok := known(textCov, i)
		switch {
		case n == 0:
			scanned[i] = true
		case !iok:
			scanned[i] = n < minPageTextChars
		case ic < scanCoverage:
			scanned[i] = false
		case !tok:
			scanned[i] = true // block coverage unknown: read the page rather than trust its layer
		default:
			scanned[i] = tc < cutoff
		}
	}
	return scanned
}

// pdfScannedPages decides which pages of a PDF are scans (see above), logging
// once when the poppler figures are not available.
func pdfScannedPages(ctx context.Context, pdfPath string, pages []string) []bool {
	name := filepath.Base(pdfPath)
	imgCov, err := pdfImageCoverage(ctx, pdfPath, len(pages))
	var textCov []float64
	if err != nil {
		imgCov = nil
		log.Printf("[docling-eif] %s: picture coverage unavailable (%v); pages are judged by the %d-character rule", name, err, minPageTextChars)
	} else {
		unknown := 0
		for _, c := range imgCov {
			if c < 0 {
				unknown++
			}
		}
		if unknown > 0 {
			log.Printf("[docling-eif] %s: the size of %d page(s) is unknown; they are judged by the %d-character rule", name, unknown, minPageTextChars)
		}
		// Text blocks are measured for the pages that passed the picture gate,
		// in runs of at most blockChunkPages; a run that fails leaves its pages
		// unknown, which makes them scans.
		textCov = make([]float64, len(pages))
		for i := range textCov {
			textCov[i] = -1
		}
		failed := 0
		for i := 0; i < len(pages); {
			if !(imgCov[i] >= scanCoverage && nonSpaceChars(pages[i]) > 0) {
				i++
				continue
			}
			j := i
			for j+1 < len(pages) && j+1-i < blockChunkPages && imgCov[j+1] >= scanCoverage && nonSpaceChars(pages[j+1]) > 0 {
				j++
			}
			cov, cerr := pdfTextCoverage(ctx, pdfPath, i+1, j+1, len(pages))
			if cerr != nil {
				failed += j - i + 1
				if failed == j-i+1 {
					log.Printf("[docling-eif] %s: text block coverage unavailable (%v); pages under a full-page picture are read as scans", name, cerr)
				}
			} else {
				for k := i; k <= j; k++ {
					textCov[k] = cov[k]
				}
			}
			i = j + 1
		}
	}
	return pdfPageScanned(pages, imgCov, textCov, scanTextCoverage())
}

// pdfImageCoverage returns, per page (1..n), the share of the page area that
// raster images cover (capped at 1), or -1 for a page whose size is unknown.
func pdfImageCoverage(ctx context.Context, pdfPath string, n int) ([]float64, error) {
	if n <= 0 {
		return nil, errors.New("no pages")
	}
	info, err := runLimited(ctx, pageInfoLimit, "pdfinfo", "-f", "1", "-l", strconv.Itoa(n), pdfPath)
	if err != nil {
		return nil, err
	}
	areas := parsePageAreas(info, n)
	list, err := runLimited(ctx, imagesListLimit, "pdfimages", "-list", "-f", "1", "-l", strconv.Itoa(n), pdfPath)
	if err != nil {
		return nil, err
	}
	return parseImageCoverage(list, areas), nil
}

// renderPages is how many pages are rendered at once: their images are all on
// disk until the last of them is read.
const renderPages = 8

// pdfPageCount is the number of pages pdfinfo reports, 0 when it is unknown.
func pdfPageCount(ctx context.Context, pdfPath string) int {
	info, err := runLimited(ctx, pageInfoLimit, "pdfinfo", pdfPath)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(info), "\n") {
		if v, ok := strings.CutPrefix(line, "Pages:"); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n
		}
	}
	return 0
}

// checkRenderSize refuses pages (first..last, 1-based) whose image at dpi would
// be over the pixel budget, before pdftoppm writes it: a 320-byte PDF with a
// huge page makes a TIFF of more than a gigabyte. The largest box of a page
// counts, since the crop box may hide a huge media box. Sizes that pdfinfo
// cannot tell are left to the check of the finished image.
func checkRenderSize(ctx context.Context, pdfPath string, first, last, dpi int) error {
	info, err := runLimited(ctx, pageInfoLimit, "pdfinfo", "-box", "-f", strconv.Itoa(first), "-l", strconv.Itoa(last), pdfPath)
	if err != nil {
		return ctx.Err()
	}
	scale := float64(dpi) / 72
	for _, line := range strings.Split(strings.ReplaceAll(string(info), "\r", ""), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[0] != "Page" {
			continue
		}
		var w, h float64
		var errs [4]error
		switch {
		case f[2] == "size:" && f[4] == "x": // Page N size: W x H pts
			w, errs[0] = strconv.ParseFloat(f[3], 64)
			h, errs[1] = strconv.ParseFloat(f[5], 64)
		case strings.HasSuffix(f[2], "Box:") && len(f) >= 7: // Page N MediaBox: X1 Y1 X2 Y2
			var v [4]float64
			for i := range v {
				v[i], errs[i] = strconv.ParseFloat(f[3+i], 64)
			}
			w, h = math.Abs(v[2]-v[0]), math.Abs(v[3]-v[1])
		default:
			continue
		}
		if errors.Join(errs[:]...) != nil {
			continue
		}
		if w, h = math.Ceil(w*scale), math.Ceil(h*scale); w*h > float64(MaxPixels()) {
			return fmt.Errorf("%w: page %s renders to %.0fx%.0f pixels at %d dpi (limit %d)", ErrImageTooLarge, f[1], w, h, dpi, MaxPixels())
		}
	}
	return nil
}

// parsePageAreas reads "Page    1 size: 612 x 792 pts (letter)" lines of pdfinfo
// into areas in square points; a page without one has area 0.
func parsePageAreas(out []byte, n int) []float64 {
	areas := make([]float64, n)
	for _, line := range strings.Split(string(bytes.ReplaceAll(out, []byte("\r"), nil)), "\n") {
		f := strings.Fields(line)
		// Page N size: W x H pts [(name)] [rot: R]
		if len(f) < 7 || f[0] != "Page" || f[2] != "size:" || f[4] != "x" {
			continue
		}
		p, err1 := strconv.Atoi(f[1])
		w, err2 := strconv.ParseFloat(f[3], 64)
		h, err3 := strconv.ParseFloat(f[5], 64)
		if err1 != nil || err2 != nil || err3 != nil || p < 1 || p > n {
			continue
		}
		areas[p-1] = w * h
	}
	return areas
}

// parseImageCoverage sums the area of the images of each page from
// "pdfimages -list". Plain images and stencils (1-bit image masks, as CCITT and
// JBIG2 scanners write them) count; masks and soft masks are the same area as
// the image they belong to and do not. The columns are
//
//	page num type width height color comp bpc enc interp object ID x-ppi y-ppi size ratio
//
// and an inline image has "[inline]" in place of "object ID", so the
// resolution is read from the right end: y-ppi is the third field from it.
func parseImageCoverage(out []byte, areas []float64) []float64 {
	cov := make([]float64, len(areas))
	for i := range cov {
		if areas[i] <= 0 {
			cov[i] = -1
		}
	}
	for _, line := range strings.Split(string(bytes.ReplaceAll(out, []byte("\r"), nil)), "\n") {
		f := strings.Fields(line)
		if len(f) < 14 || (f[2] != "image" && f[2] != "stencil") {
			continue
		}
		p, err1 := strconv.Atoi(f[0])
		w, err2 := strconv.ParseFloat(f[3], 64)
		h, err3 := strconv.ParseFloat(f[4], 64)
		xppi, err4 := strconv.ParseFloat(f[len(f)-4], 64)
		yppi, err5 := strconv.ParseFloat(f[len(f)-3], 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil ||
			p < 1 || p > len(areas) || xppi <= 0 || yppi <= 0 || areas[p-1] <= 0 {
			continue
		}
		cov[p-1] += (w / xppi * 72) * (h / yppi * 72) / areas[p-1]
	}
	for i := range cov {
		if cov[i] > 0 {
			cov[i] = math.Min(cov[i], 1)
		}
	}
	return cov
}

// pdfTextCoverage returns, per page (1..n), the share of the page covered by
// the text blocks of its layer (pdftotext -bbox-layout), for the pages first to
// last (1-based); other pages are -1.
func pdfTextCoverage(ctx context.Context, pdfPath string, first, last, n int) ([]float64, error) {
	out, err := runLimited(ctx, textBlocksLimit, "pdftotext", "-bbox-layout", "-f", strconv.Itoa(first), "-l", strconv.Itoa(last), pdfPath, "-")
	if err != nil {
		return nil, err
	}
	cov := parseTextCoverage(out, first, n)
	if cov == nil {
		return nil, errors.New("pdftotext -bbox-layout listed no page")
	}
	return cov, nil
}

var (
	bboxPageRe  = regexp.MustCompile(`<page\s+width="([0-9.eE+-]+)"\s+height="([0-9.eE+-]+)"`)
	bboxBlockRe = regexp.MustCompile(`<block\s+xMin="([0-9.eE+-]+)"\s+yMin="([0-9.eE+-]+)"\s+xMax="([0-9.eE+-]+)"\s+yMax="([0-9.eE+-]+)"`)
)

// parseTextCoverage sums the block areas of each <page> of a -bbox-layout
// listing that starts at page first. It returns nil without any page.
func parseTextCoverage(out []byte, first, n int) []float64 {
	cov := make([]float64, n)
	for i := range cov {
		cov[i] = -1
	}
	page, area, sum, pages := -1, 0.0, 0.0, 0
	flush := func() {
		if page >= 0 && page < n && area > 0 {
			cov[page] = math.Min(sum/area, 1)
		}
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		if m := bboxPageRe.FindSubmatch(line); m != nil {
			flush()
			w, _ := strconv.ParseFloat(string(m[1]), 64)
			h, _ := strconv.ParseFloat(string(m[2]), 64)
			page, area, sum = first-1+pages, w*h, 0
			pages++
		} else if page >= 0 {
			for _, m := range bboxBlockRe.FindAllSubmatch(line, -1) {
				var v [4]float64
				for i := range v {
					v[i], _ = strconv.ParseFloat(string(m[i+1]), 64)
				}
				if v[2] > v[0] && v[3] > v[1] {
					sum += (v[2] - v[0]) * (v[3] - v[1])
				}
			}
		}
	}
	flush()
	if pages == 0 {
		return nil
	}
	return cov
}

// mergeLayer joins the OCR text of a scanned page with its own text layer. The
// reading of the picture is the page and comes first; the lines of the layer
// whose text (whitespace collapsed, case folded) the reading does not already
// contain follow it. A layer line is never replaced by OCR text and never
// dropped, only not duplicated. When OCR read nothing the layer is the page.
func mergeLayer(layer, md string) string {
	layer = strings.TrimSpace(layer)
	if nonSpaceChars(layer) == 0 {
		return md
	}
	if nonSpaceChars(md) == 0 {
		return promoteNumberedHeadings(layer)
	}
	// Compared on word boundaries: "PAID" is not in "unpaid", "Ref 9981" not in "Ref 99812".
	have := " " + normalizeLine(md) + " "
	var extra []string
	for _, line := range strings.Split(layer, "\n") {
		if n := normalizeLine(line); n != "" && !strings.Contains(have, " "+n+" ") {
			extra = append(extra, strings.TrimSpace(line))
		}
	}
	if len(extra) == 0 {
		return md
	}
	return strings.TrimSpace(md) + "\n\n" + strings.Join(extra, "\n")
}

func normalizeLine(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// limitedBuffer keeps the last 4 KB written to it (the stderr of a helper): the
// message that says why it failed comes after whatever it warned about first.
type limitedBuffer struct{ b []byte }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > 4096 {
		l.b = append([]byte(nil), l.b[len(l.b)-4096:]...)
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return string(l.b) }
