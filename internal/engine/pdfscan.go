package engine

import (
	"bytes"
	"context"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

// Which PDF pages are scans.
//
// A character count cannot tell a scan from a text page: a scanned page with a
// stamped title or a header has a short text layer, and so has a real cover
// page or a short last page. What separates them is the page's picture: a scan
// is one (or a few strips of) raster image covering the page, a text page
// carries no such image. So a page needs OCR when
//
//   - its text layer is empty (fewer than minPageTextChars non-space
//     characters) and no image information is available (the old rule), or
//   - it has no text at all, or
//   - raster images cover at least scanCoverage of the page and the text layer
//     is thin (fewer than denseTextChars non-space characters). A scan whose
//     OCR layer is dense keeps its layer, a page with a background picture and
//     real body text too.
//
// The image area comes from pdfimages -list (pixel size over the resolution it
// is drawn at, so a clipped or tiled image counts for what it covers) and the
// page size from pdfinfo, both in poppler-utils next to pdftotext. If either
// fails the old character rule applies. A thin-text page that has a picture but
// cannot be read (no OCR, no VLM) keeps its text layer.
const (
	// minPageTextChars is the fallback when the images of a page are unknown:
	// fewer non-space characters than this and the page is a scan.
	minPageTextChars = 20
	// scanCoverage is the share of the page area the raster images must cover.
	scanCoverage = 0.5
	// denseTextChars is the text layer that is trusted over the picture: a
	// page with this many non-space characters is read from its text layer.
	denseTextChars = 250
)

// pdfPageScanned reports, per page, whether the page needs OCR. pages are the
// pdftotext texts. coverage is the image coverage per page (nil when unknown).
func pdfPageScanned(pages []string, coverage []float64) []bool {
	scanned := make([]bool, len(pages))
	for i, t := range pages {
		n := nonSpaceChars(t)
		switch {
		case n == 0:
			scanned[i] = true
		case i >= len(coverage) || coverage[i] < 0:
			scanned[i] = n < minPageTextChars
		default:
			scanned[i] = coverage[i] >= scanCoverage && n < denseTextChars
		}
	}
	return scanned
}

// pdfImageCoverage returns, per page (1..n), the share of the page area that
// raster images cover (capped at 1), or -1 for a page it knows nothing about.
// It returns nil when the poppler tools cannot tell.
func pdfImageCoverage(ctx context.Context, pdfPath string, n int) []float64 {
	if n <= 0 {
		return nil
	}
	info, err := exec.CommandContext(ctx, "pdfinfo", "-f", "1", "-l", strconv.Itoa(n), pdfPath).Output()
	if err != nil {
		return nil
	}
	areas := parsePageAreas(info, n)
	list, err := exec.CommandContext(ctx, "pdfimages", "-list", "-f", "1", "-l", strconv.Itoa(n), pdfPath).Output()
	if err != nil {
		return nil
	}
	return parseImageCoverage(list, areas)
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

// parseImageCoverage sums the area of the plain images of each page from
// "pdfimages -list" (masks and soft masks are the same area as the image they
// belong to and are not counted).
//
//	page   num  type   width height color comp bpc  enc interp  object ID x-ppi y-ppi size ratio
func parseImageCoverage(out []byte, areas []float64) []float64 {
	cov := make([]float64, len(areas))
	for i := range cov {
		cov[i] = 0
		if areas[i] <= 0 {
			cov[i] = -1
		}
	}
	for _, line := range strings.Split(string(bytes.ReplaceAll(out, []byte("\r"), nil)), "\n") {
		f := strings.Fields(line)
		if len(f) < 14 || f[2] != "image" {
			continue
		}
		p, err1 := strconv.Atoi(f[0])
		w, err2 := strconv.ParseFloat(f[3], 64)
		h, err3 := strconv.ParseFloat(f[4], 64)
		xppi, err4 := strconv.ParseFloat(f[12], 64)
		yppi, err5 := strconv.ParseFloat(f[13], 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil ||
			p < 1 || p > len(areas) || xppi <= 0 || yppi <= 0 || areas[p-1] <= 0 {
			continue
		}
		cov[p-1] += (w / xppi * 72) * (h / yppi * 72) / areas[p-1]
	}
	for i := range cov {
		cov[i] = math.Min(cov[i], 1)
	}
	return cov
}
