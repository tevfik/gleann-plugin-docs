package indra

import (
	"math"
	"runtime"
	"sync"
)

// Deskew follows indra-ocr 1.2.0's estimate_skew and rotate_page: a scanned page tilted by a fraction of a degree
// is levelled before its lines are detected and cut. It is image preparation on the processor, not a network.

const (
	deskewMax   = 45.0 // degrees searched either way
	deskewMin   = 0.3  // smaller tilts are left alone (the finest search step is 0.1)
	previewSide = 1600 // the search reads the page shrunk to at most this long side
	fineSide    = 800  // long side of the thumbnail the refinement scores on
	coarseSide  = fineSide * 3 / 16
	maxWorkers  = 8
)

// OpenCV's fixed-point warp: coordinates carry 5 fractional bits (computed with 10), weights 15 bits.
const (
	warpABBits = 10
	warpBits   = 5
	warpTab    = 1 << warpBits
)

// rotationMatrix is OpenCV's getRotationMatrix2D at scale 1: degrees counter-clockwise about (cx, cy), as the
// 2x3 matrix [m0 m1 m2; m3 m4 m5].
func rotationMatrix(cx, cy, degrees float64) [6]float64 {
	a := degrees * math.Pi / 180
	al, be := math.Cos(a), math.Sin(a)
	return [6]float64{al, be, (1-al)*cx - be*cy, -be, al, be*cx + (1-al)*cy}
}

// invertAffine is OpenCV's invertAffineTransform.
func invertAffine(m [6]float64) [6]float64 {
	d := m[0]*m[4] - m[1]*m[3]
	if d != 0 {
		d = 1 / d
	}
	a11, a22 := m[4]*d, m[0]*d
	a12, a21 := -m[1]*d, -m[3]*d
	return [6]float64{a11, a12, -a11*m[2] - a12*m[5], a21, a22, -a21*m[2] - a22*m[5]}
}

// warp is cv2.warpAffine(page, m, same size, INTER_LINEAR) for an 8-bit image, byte for byte as OpenCV 4.x computes it (5.x rounds differently): the inverse map is
// evaluated in OpenCV's fixed point, with 1/32 pixel positions and 15-bit bilinear weights. A pixel mapped from
// outside the page reads as border (0..255), or the nearest edge pixel when border is negative.
func (g *Gray) warp(m [6]float64, border int) *Gray {
	im := invertAffine(m)
	out := &Gray{W: g.W, H: g.H, Pix: make([]uint8, g.W*g.H)}
	at := func(x, y int) int32 {
		if x < 0 || y < 0 || x >= g.W || y >= g.H {
			if border >= 0 {
				return int32(border)
			}
			x, y = min(max(x, 0), g.W-1), min(max(y, 0), g.H-1)
		}
		return int32(g.Pix[y*g.W+x])
	}
	const scale = 1 << warpABBits
	const roundDelta = scale / warpTab / 2
	adelta := make([]int, g.W)
	bdelta := make([]int, g.W)
	for x := range adelta {
		adelta[x] = roundEven(im[0] * float64(x) * scale)
		bdelta[x] = roundEven(im[3] * float64(x) * scale)
	}
	g.warpRows(out, func(y int) {
		x0 := roundEven((im[1]*float64(y)+im[2])*scale) + roundDelta
		y0 := roundEven((im[4]*float64(y)+im[5])*scale) + roundDelta
		row := out.Pix[y*g.W : (y+1)*g.W]
		for x := range row {
			fx := (x0 + adelta[x]) >> (warpABBits - warpBits)
			fy := (y0 + bdelta[x]) >> (warpABBits - warpBits)
			ix, iy := fx>>warpBits, fy>>warpBits
			ax, ay := int32(fx&(warpTab-1)), int32(fy&(warpTab-1))
			var p00, p10, p01, p11 int32
			if ix >= 0 && iy >= 0 && ix+1 < g.W && iy+1 < g.H { // all four inside: read directly (same values as at)
				i := iy*g.W + ix
				p00, p10 = int32(g.Pix[i]), int32(g.Pix[i+1])
				p01, p11 = int32(g.Pix[i+g.W]), int32(g.Pix[i+g.W+1])
			} else {
				p00, p10, p01, p11 = at(ix, iy), at(ix+1, iy), at(ix, iy+1), at(ix+1, iy+1)
			}
			// the weights are the 1/32 fractions times 2^15 / 32^2, exact in 15 bits
			s := p00*((warpTab-ax)*(warpTab-ay)*32) +
				p10*(ax*(warpTab-ay)*32) +
				p01*((warpTab-ax)*ay*32) +
				p11*(ax*ay*32)
			v := (s + 1<<14) >> 15
			row[x] = uint8(min(max(v, 0), 255))
		}
	})
	return out
}

// warpRows runs f over the rows of out: a page-sized warp (RotatePage) splits its rows over the CPUs; the small
// thumbnails of the skew search stay on one goroutine (sharpnessAll already scores angles in parallel).
func (g *Gray) warpRows(out *Gray, f func(y int)) {
	if g.W*g.H < 1<<20 {
		for y := 0; y < out.H; y++ {
			f(y)
		}
		return
	}
	out.rows(f)
}

// shrinkTo returns the page area-averaged to side pixels on its longer side (cv2.resize INTER_AREA, bilinear when enlarging, sizes rounded
// half to even as Python does). With keepSmall a page already within side is returned as it is.
func (g *Gray) shrinkTo(side int, keepSmall bool) *Gray {
	s := float64(side) / float64(max(g.W, g.H))
	if keepSmall && s >= 1 {
		return g
	}
	// cv2.resize INTER_AREA falls back to bilinear when it enlarges
	return g.Resize(max(1, roundEven(float64(g.W)*s)), max(1, roundEven(float64(g.H)*s)), s <= 1)
}

// inkThumb is the page shrunk to side with ink bright (255 - grey), so the border of a turned page is blank.
func inkThumb(g *Gray, side int) *Gray {
	t := g.shrinkTo(side, false)
	out := &Gray{W: t.W, H: t.H, Pix: make([]uint8, len(t.Pix))}
	for i, v := range t.Pix {
		out.Pix[i] = 255 - v
	}
	return out
}

// rowSharpness scores an angle: the ink turned by a degrees, its horizontal profile (the ink sum of each row) is
// sharpest, the sum of squared row-to-row steps largest, when the text rows lie level.
func rowSharpness(ink *Gray, a float64) float64 {
	r := ink.warp(rotationMatrix(float64(ink.W)/2, float64(ink.H)/2, a), 0)
	var s float64
	var prev int64
	for y := 0; y < r.H; y++ {
		var p int64
		for _, v := range r.Pix[y*r.W : (y+1)*r.W] {
			p += int64(v)
		}
		if y > 0 {
			d := float64(p - prev)
			s += d * d
		}
		prev = p
	}
	return s
}

// sharpnessAll scores the angles on up to min(CPUs, 8) goroutines. The scores are those of scoring one by one.
func sharpnessAll(ink *Gray, angles []float64) []float64 {
	out := make([]float64, len(angles))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, min(runtime.NumCPU(), maxWorkers)))
	for i, a := range angles {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			out[i] = rowSharpness(ink, a)
			<-sem
		}()
	}
	wg.Wait()
	return out
}

// arange is numpy's arange(start, stop + 1e-6, step).
func arange(start, stop, step float64) []float64 {
	n := int(math.Ceil((stop + 1e-6 - start) / step))
	out := make([]float64, n)
	for i := range out {
		out[i] = start + float64(i)*step
	}
	return out
}

// EstimateSkew returns the degrees, counter-clockwise, that turn the text rows of the page level. It searches in
// three passes: every 2 degrees over +-45 on a 150 pixel thumbnail; 0.5 degree steps within 2 degrees of the two
// best of those and of 0 on an 800 pixel one; then 0.1 degree steps within half a degree of the winner. A page
// with almost no ink has no rows and gives 0.
func EstimateSkew(page *Gray) float64 {
	small := page.shrinkTo(previewSide, true)
	fine := inkThumb(small, fineSide)
	var ink int64
	for _, v := range fine.Pix {
		ink += int64(v)
	}
	if float64(ink)/float64(max(1, len(fine.Pix))) < 0.003*255 {
		return 0
	}
	grid := arange(-deskewMax, deskewMax, 2)
	scores := sharpnessAll(inkThumb(small, coarseSide), grid)
	// the two best grid angles (the last two of numpy's argsort, ties to the later angle)
	best1, best2 := -1, -1
	for i, v := range scores {
		switch {
		case best1 < 0 || v >= scores[best1]:
			best2, best1 = best1, i
		case best2 < 0 || v >= scores[best2]:
			best2 = i
		}
	}
	starts := []float64{0}
	for _, i := range []int{best2, best1} {
		if i >= 0 && grid[i] != 0 {
			starts = append(starts, grid[i])
		}
	}
	var mid []float64
	seen := map[float64]bool{}
	for _, s := range starts {
		for _, a := range arange(s-2, s+2, 0.5) {
			if !seen[a] {
				seen[a] = true
				mid = append(mid, a)
			}
		}
	}
	a := argmax(mid, sharpnessAll(fine, mid))
	last := arange(a-0.5, a+0.5, 0.1)
	return argmax(last, sharpnessAll(fine, last))
}

// argmax returns the angle with the highest score (the first on a tie).
func argmax(angles, scores []float64) float64 {
	b := 0
	for i := range scores {
		if scores[i] > scores[b] {
			b = i
		}
	}
	return angles[b]
}

// RotatePage turns the page by degrees counter-clockwise about its centre, same size, the edges replicated.
func RotatePage(page *Gray, degrees float64) *Gray {
	return page.warp(rotationMatrix(float64(page.W)/2, float64(page.H)/2, degrees), -1)
}

// unrotateBox maps a box on RotatePage(page, degrees) back onto the page: the bounding box of its four corners
// turned back, clipped to w x h.
func unrotateBox(b [4]float64, degrees float64, w, h int) [4]float64 {
	m := rotationMatrix(float64(w)/2, float64(h)/2, -degrees)
	xs := [4]float64{b[0], b[2], b[0], b[2]}
	ys := [4]float64{b[1], b[1], b[3], b[3]}
	x0, y0, x1, y1 := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for i := range xs {
		x := m[0]*xs[i] + m[1]*ys[i] + m[2]
		y := m[3]*xs[i] + m[4]*ys[i] + m[5]
		x0, x1 = math.Min(x0, x), math.Max(x1, x)
		y0, y1 = math.Min(y0, y), math.Max(y1, y)
	}
	clip := func(v, hi float64) float64 { return math.Min(math.Max(v, 0), hi) }
	return [4]float64{clip(x0, float64(w)), clip(y0, float64(h)), clip(x1, float64(w)), clip(y1, float64(h))}
}
