package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Which PDF pages are scans.
//
// A character count cannot tell a scan from a text page: a scanned page with a
// stamped title, a header or a footer block has a short or partial text layer,
// and so has a real cover page or a short last page. Two things separate them:
// a scan is one (or a few strips of) raster image covering the page, and its
// text layer covers only a small part of it. So a page needs OCR when
//
//   - it has no text at all, or
//   - raster images cover at least scanCoverage of the page and the text blocks
//     of its layer cover less than scanTextCoverage of the page, whatever the
//     number of characters (a 300-character footer block under a full-page scan
//     is a scan; a dense text page over a background picture is not), or
//   - a coverage figure is missing and the character rule stands in for it:
//     picture known and text blocks unknown, a layer under denseTextChars
//     characters is a scan; picture unknown, a layer under minPageTextChars is.
//
// A page with no page-sized picture is never a scan, however short its text. A
// scan that covers under half of its page (a receipt on A4) is not detected.
//
// The numbers come from pdfimages -list (pixels over the resolution they are
// drawn at; image, stencil and inline images count, masks do not), pdfinfo
// (page size) and pdftotext -bbox-layout (text blocks), all of poppler-utils.
// Each runs with a time and an output limit; when one fails the figure is
// unknown, the fallback above applies, and the document logs it once.
// A page that is a scan by this rule but cannot be read (no OCR, no VLM), or
// whose OCR answers nothing, keeps its text layer.
const (
	// minPageTextChars is the fallback when nothing is known of a page's pictures.
	minPageTextChars = 20
	// scanCoverage is the share of the page area the raster images must cover.
	scanCoverage = 0.5
	// scanTextCoverage is the share of the page the text blocks may cover on a
	// scan. A dense text page has blocks over 0.5 to 0.6 of it (margins aside);
	// a footer, a stamp, a signature or a Bates block covers under 0.1; a slide
	// with a few bullets over a photo about 0.2. A layer over a third of the page
	// is one worth keeping; a scan whose own OCR layer is that large was already read.
	scanTextCoverage = 0.35
	// denseTextChars is the character rule for a page whose text blocks are unknown.
	denseTextChars = 250
)

// Limits of the poppler helpers, which run on untrusted PDFs: a 130 KB PDF can
// make pdfimages print hundreds of megabytes. Variables so tests can lower them.
var (
	popplerTimeout   = 30 * time.Second
	imagesListLimit  = int64(4 << 20)
	pageInfoLimit    = int64(1 << 20)
	textBlocksLimit  = int64(32 << 20)
	errPopplerOutput = errors.New("output over its limit")
)

// runLimited runs a command with a deadline and reads at most limit bytes of
// its output; more kills it and is errPopplerOutput.
func runLimited(ctx context.Context, limit int64, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, popplerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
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
// page, -1 or missing when unknown.
func pdfPageScanned(pages []string, imgCov, textCov []float64) []bool {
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
		case tok:
			scanned[i] = tc < scanTextCoverage
		default:
			scanned[i] = n < denseTextChars
		}
	}
	return scanned
}

// pdfScannedPages decides which pages of a PDF are scans (see above), logging
// once when the poppler figures are not available.
func pdfScannedPages(ctx context.Context, pdfPath string, pages []string) []bool {
	imgCov, err := pdfImageCoverage(ctx, pdfPath, len(pages))
	var textCov []float64
	if err == nil {
		first, last := 0, -1
		for i, c := range imgCov {
			if c >= scanCoverage && nonSpaceChars(pages[i]) > 0 {
				if last < 0 {
					first = i
				}
				last = i
			}
		}
		if last >= 0 {
			if textCov, err = pdfTextCoverage(ctx, pdfPath, first+1, last+1, len(pages)); err != nil {
				textCov = nil
				log.Printf("[docling-eif] %s: text block coverage unavailable (%v); pages under a full-page picture are judged by the %d-character rule", filepath.Base(pdfPath), err, denseTextChars)
			}
		}
	} else {
		log.Printf("[docling-eif] %s: picture coverage unavailable (%v); pages are judged by the %d-character rule", filepath.Base(pdfPath), err, minPageTextChars)
	}
	if err == nil {
		unknown := 0
		for _, c := range imgCov {
			if c < 0 {
				unknown++
			}
		}
		if unknown > 0 {
			log.Printf("[docling-eif] %s: the size of %d page(s) is unknown; they are judged by the %d-character rule", filepath.Base(pdfPath), unknown, minPageTextChars)
		}
	}
	return pdfPageScanned(pages, imgCov, textCov)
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

// layerSurvives reports whether a page that is a scan by the rule above but has
// a text layer keeps that layer when its OCR fails with err. Losing the picture
// part silently is the lesser evil only when the layer is substantial (at least
// denseTextChars characters: the page reads as it did before OCR was asked
// for); a thin layer (a stamped title, a header) is not the page, so the
// failure ends the conversion. An outage always does: it is retryable, and the
// page would be read once the server is back.
func layerSurvives(layer string, err error) bool {
	return nonSpaceChars(layer) >= denseTextChars && !fatalOCR(err) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func logLayerKept(pdfPath string, page int, err error) {
	log.Printf("[docling-eif] %s: page %d: OCR failed (%v); its text layer is kept and the picture content is not read", filepath.Base(pdfPath), page, err)
}

// mergeLayer joins the OCR text of a scanned page with its own text layer. The
// reading of the picture is the page; the layer is kept when OCR found nothing,
// and next to a reading shorter than the layer (a partial reading must not
// lose a footer or a stamp that only the layer has).
func mergeLayer(layer, md string) string {
	layer = strings.TrimSpace(layer)
	switch {
	case nonSpaceChars(layer) == 0:
		return md
	case nonSpaceChars(md) == 0:
		return promoteNumberedHeadings(layer)
	case nonSpaceChars(md) < nonSpaceChars(layer):
		return strings.TrimSpace(md) + "\n\n" + layer
	}
	return md
}

// limitedBuffer keeps the first 4 KB written to it (the stderr of a helper).
type limitedBuffer struct{ b []byte }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := 4096 - len(l.b); room > 0 {
		l.b = append(l.b, p[:min(len(p), room)]...)
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return string(l.b) }
