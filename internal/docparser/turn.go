package docparser

import (
	"context"
	"image"
	"image/draw"
	"sort"
)

// EXIF orientations of a page that was scanned sideways or upside down.
const (
	turnHalf  = 3 // turn by 180 degrees
	turnRight = 6 // turn by 90 degrees clockwise
	turnLeft  = 8 // turn by 90 degrees counter-clockwise
)

const (
	turnSample  = 5   // lines read to tell which way up a page is
	turnReads   = 0.8 // mean confidence at which the lines are the right way up
	turnMinGain = 0.2 // what a turn must add to it
)

// pageTurn returns the orientation in which the lines of a page can be read, 0
// when it is the right way up. The line boxes tell a sideways page (they are
// taller than wide), but not which side is up: a few long lines are read in each
// direction and the recogniser's confidence decides.
func (p *Parser) pageTurn(ctx context.Context, img image.Image, lines []image.Rectangle) (int, error) {
	wide, tall := 0, 0
	for _, r := range lines {
		if r.Dy() > 2*r.Dx() {
			tall += r.Dy()
		} else {
			wide += r.Dx()
		}
	}
	turns := []int{turnHalf}
	if tall > 2*wide {
		turns = []int{turnRight, turnLeft}
	}
	if len(lines) == 0 {
		return 0, nil
	}
	read := func(turn int) (float32, error) { return p.sampleConf(ctx, img, lines, turn) }
	best, turn := float32(0), 0
	if len(turns) == 1 { // a sideways line reads as nothing or noise: no need to try
		var err error
		if best, err = read(0); err != nil || best >= turnReads {
			return 0, err
		}
	}
	for _, o := range turns {
		conf, err := read(o)
		if err != nil {
			return 0, err
		}
		if conf > best+turnMinGain && conf >= turnReads-turnMinGain {
			best, turn = conf, o
		}
	}
	return turn, nil
}

// sampleConf is the mean confidence of the recogniser on the most line-like of
// the given boxes, each turned as orientation says.
func (p *Parser) sampleConf(ctx context.Context, img image.Image, lines []image.Rectangle, orientation int) (float32, error) {
	shape := func(r image.Rectangle) float64 { // long and thin: text, not a drawing
		return float64(max(r.Dx(), r.Dy())) / float64(max(1, min(r.Dx(), r.Dy())))
	}
	sample := append([]image.Rectangle(nil), lines...)
	sort.SliceStable(sample, func(i, j int) bool { return shape(sample[i]) > shape(sample[j]) })
	sample = sample[:min(len(sample), turnSample)]
	if len(sample) == 0 {
		return 0, nil
	}
	var sum float32
	if orientation == 0 { // every page: read the sample in parallel
		read, err := p.ocr.recognizeAligned(ctx, img, sample, p.opts.Workers, nil)
		for _, l := range read {
			sum += l.Conf
		}
		return sum / float32(len(sample)), err
	}
	for _, r := range sample {
		_, conf, err := p.ocr.Recognize(ctx, Upright(cropImage(img, r), orientation))
		if err != nil {
			return 0, err
		}
		sum += conf
	}
	return sum / float32(len(sample)), nil
}

// levelled returns the page Options.Level makes of img when its lines read at
// least as well as before: long slanted lines of a drawing look like tilted text
// to the estimate.
func (p *Parser) levelled(ctx context.Context, img image.Image) (image.Image, error) {
	if p.opts.Level == nil {
		return img, nil
	}
	level := p.opts.Level(img)
	if level == img {
		return img, nil
	}
	var conf [2]float32
	for i, im := range []image.Image{img, level} {
		lines, err := p.ocr.DetectLines(ctx, im)
		if err != nil {
			return nil, err
		}
		if conf[i], err = p.sampleConf(ctx, im, lines, 0); err != nil {
			return nil, err
		}
	}
	if conf[1] < conf[0] {
		return img, nil
	}
	return level, nil
}

// Upright turns img the way its EXIF orientation says it is to be seen.
func Upright(img image.Image, orientation int) image.Image {
	if orientation < 2 || orientation > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	src, ok := img.(*image.RGBA)
	if !ok || b.Min != (image.Point{}) {
		src = image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	}
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			copy(dst.Pix[dst.PixOffset(x, y):][:4], src.Pix[src.PixOffset(sx, sy):][:4])
		}
	}
	return dst
}
