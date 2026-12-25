package indra

import (
	"context"
	"sort"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// turnMinChars is what a line must hold to count as read: a rule or a speck reads as one sure character.
const turnMinChars = 3

// pageTurn returns the orientation in which a page that read badly (conf) can be read, 0 when no turn helps. The
// detector finds lines on a page that is upside down, but only noise or nothing on a sideways one, so the lines are
// looked for again on each turn's axis. The rule is the default OCR's (docparser.PickTurn).
func (p *Parser) pageTurn(ctx context.Context, g *Gray, conf float32) (int, error) {
	p.m.ctx = ctx // the caller holds p.mu
	if blank(g) {
		return 0, nil
	}
	return docparser.PickTurn(conf, []int{docparser.TurnHalf, docparser.TurnRight, docparser.TurnLeft}, p.turnReader(g))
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
