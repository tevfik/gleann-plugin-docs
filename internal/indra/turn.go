package indra

import (
	"context"
	"sort"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

const (
	// turnMinChars is what a line must hold to count as read: a rule or a speck reads as one sure character.
	turnMinChars = 3
	// turnFewChars is the text above which a page that reads well is not questioned; a stamp has less.
	turnFewChars = 200
	// turnThinInk is the share of a page's ink its lines hold at least when they are the text of the page.
	turnThinInk = 0.3
)

// upright returns the reading of g in the orientation that gives its text: pg, the reading of the page as it is,
// unless another one is clearly better. A page is questioned when its lines read badly, and when the few lines it has
// hold little of its ink: on a sideways page the detector finds only what was written along the edge, a stamp say,
// and that may read well.
func (p *Parser) upright(ctx context.Context, g *Gray, pg *page) (*page, error) {
	if pg.conf >= docparser.TurnReads && !pg.thin { // nearly every scan: nothing is tried
		return pg, nil
	}
	turns, err := p.pageTurns(ctx, g, pg)
	if err != nil {
		return nil, err
	}
	best, atLeast := pg, pg.chars
	if pg.conf >= docparser.TurnReads {
		atLeast *= 2 // a caption stays, however long the axis title next to it is
	}
	for _, turn := range turns {
		turned, err := p.readGray(ctx, g.turn(turn), nil, time.Now())
		if err != nil {
			return nil, err
		}
		if turned.chars > atLeast { // else a sideways stamp or axis title spoke for the page
			best, atLeast = turned, turned.chars
		}
	}
	return best, nil
}

// pageTurns returns the orientations in which the page may be the right way up, none when no turn helps. The detector
// finds lines on a page that is upside down, but only noise or nothing on a sideways one, so the lines are looked for
// again on each turn's axis. The rule is the default OCR's (docparser.PickTurn).
func (p *Parser) pageTurns(ctx context.Context, g *Gray, pg *page) ([]int, error) {
	p.m.ctx = ctx // the caller holds p.mu
	if blank(g) {
		return nil, nil
	}
	read := p.turnReader(g)
	var out []int
	if pg.conf < docparser.TurnReads {
		half, err := docparser.PickTurn(pg.conf, []int{docparser.TurnHalf}, read)
		if err != nil {
			return nil, err
		}
		if half != 0 {
			out = append(out, half)
			if !pg.thin {
				return out, nil
			}
		}
	}
	conf := pg.conf
	if pg.thin {
		conf = 0 // it is not the confidence of the page's text
	}
	side, err := docparser.PickTurn(conf, []int{docparser.TurnRight, docparser.TurnLeft}, read)
	if err != nil {
		return nil, err
	}
	if side != 0 {
		out = append(out, side)
	}
	return out, nil
}

// thinLines reports whether the boxes hold less than turnThinInk of the ink of the page: the pixels that stand out
// from its background, the most common shade.
func thinLines(g *Gray, boxes []Box) bool {
	const step = 48 // paper noise and shadows stay under it
	var hist [256]int
	for _, v := range g.Pix {
		hist[v]++
	}
	paper := 0
	for v, n := range hist {
		if n > hist[paper] {
			paper = v
		}
	}
	var ink [256]bool
	all := 0
	for v, n := range hist {
		if v < paper-step || v > paper+step {
			ink[v] = true
			all += n
		}
	}
	in := 0
	for _, b := range boxes {
		x0, x1 := max(0, int(b.X0)), min(g.W, int(b.X1+1))
		for y := max(0, int(b.Y0)); y < min(g.H, int(b.Y1+1)); y++ {
			for x := x0; x < x1; x++ {
				if ink[g.Pix[y*g.W+x]] {
					in++
				}
			}
		}
	}
	return float64(in) < turnThinInk*float64(all)
}

// turnReader returns the function that reads a sample of g's lines in an orientation. The two turns of one axis share
// the level page and its line boxes.
func (p *Parser) turnReader(g *Gray) func(turn int) (float32, error) {
	var level *Gray
	var lines []Box
	base := -1
	return func(turn int) (float32, error) {
		axis, flip := 0, turn == docparser.TurnHalf
		if turn != docparser.TurnHalf {
			axis, flip = docparser.TurnRight, turn == docparser.TurnLeft
		}
		if axis != base {
			base, level = axis, g.turn(axis)
			if a := EstimateSkew(level); a >= deskewMin || a <= -deskewMin {
				level = RotatePage(level, a)
			}
			boxes, err := p.m.Detect(level)
			if err != nil {
				return 0, err
			}
			lines = lineLike(boxes)
		}
		if len(lines) == 0 {
			return 0, nil
		}
		page, sample := level, lines
		if flip {
			page = level.turn(docparser.TurnHalf)
			sample = make([]Box, len(lines))
			w, h := float64(level.W), float64(level.H)
			for i, b := range lines {
				sample[i] = Box{X0: w - b.X1, Y0: h - b.Y1, X1: w - b.X0, Y1: h - b.Y0, Score: b.Score}
			}
		}
		read, err := p.m.Recognize(page, sample)
		return sampleConf(read), err
	}
}

// lineLike returns the most line-like boxes (the longest for their height), at most docparser.TurnSample.
func lineLike(boxes []Box) []Box {
	out := append([]Box(nil), boxes...)
	shape := func(b Box) float64 { return (b.X1 - b.X0) / max(1, b.H()) }
	sort.SliceStable(out, func(i, j int) bool { return shape(out[i]) > shape(out[j]) })
	return out[:min(len(out), docparser.TurnSample)]
}

// sampleConf is the mean confidence of the most line-like lines, 0 for none; a line of a character or two counts as
// not read.
func sampleConf(lines []Line) float32 {
	conf := make(map[Box]float64, len(lines))
	boxes := make([]Box, len(lines))
	for i, l := range lines {
		boxes[i] = l.Box
		if len(l.Toks) >= turnMinChars {
			conf[l.Box] = l.Conf
		}
	}
	sample := lineLike(boxes)
	if len(sample) == 0 {
		return 0
	}
	var sum float64
	for _, b := range sample {
		sum += conf[b]
	}
	return float32(sum / float64(len(sample)))
}

// readChars counts the characters of the lines that read well.
func readChars(lines []Line) int {
	n := 0
	for _, l := range lines {
		if l.Conf >= docparser.TurnReads {
			n += len(l.Toks)
		}
	}
	return n
}

// blank reports a page with almost no ink (EstimateSkew's rule): there is nothing to turn.
func blank(g *Gray) bool {
	var ink int64
	for _, v := range g.Pix {
		ink += int64(255 - v)
	}
	return float64(ink) < 0.003*255*float64(max(1, len(g.Pix)))
}

// turn returns the page turned as docparser.Upright does (half, right or left; anything else is the page itself).
func (g *Gray) turn(orientation int) *Gray {
	w, h := g.W, g.H
	var at func(x, y int) int // the source pixel of (x, y)
	switch orientation {
	case docparser.TurnHalf:
		at = func(x, y int) int { return (h-1-y)*w + w - 1 - x }
	case docparser.TurnRight:
		w, h = h, w
		at = func(x, y int) int { return (g.H-1-x)*g.W + y }
	case docparser.TurnLeft:
		w, h = h, w
		at = func(x, y int) int { return x*g.W + g.W - 1 - y }
	default:
		return g
	}
	out := &Gray{W: w, H: h, Pix: make([]uint8, w*h)}
	out.rows(func(y int) {
		row := out.Pix[y*w : (y+1)*w]
		for x := range row {
			row[x] = g.Pix[at(x, y)]
		}
	})
	return out
}
