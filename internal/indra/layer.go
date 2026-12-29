package indra

import (
	"context"
	"image"
	"math"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// wordGap is the least gap between two words of a line, in line heights.
const wordGap = 0.1

// ReadWithLayer reads a digital page for the TableBoxes, LayoutBlocks and ReadRegion calls that follow it on the
// same img. words is the page's text layer in image pixels: a detected line that holds words of it takes its text
// from them, and the recogniser, which is most of the work on a page, reads only the lines that are drawn.
func (p *Parser) ReadWithLayer(ctx context.Context, img image.Image, words []docparser.LayerWord) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errParserClosed
	}
	pg, err := p.readGray(ctx, FromImage(img), words, time.Now())
	if err != nil {
		return err
	}
	p.lastImg, p.lastPage = img, pg
	return nil
}

// recognizeRest is Recognize for a page with a text layer: only the boxes without a word go to the recogniser.
func (m *Model) recognizeRest(g *Gray, boxes []Box, words []docparser.LayerWord) ([]Line, error) {
	lines := m.layerLines(boxes, words)
	var rest []Box
	var at []int
	for i, l := range lines {
		if l.Text == "" {
			rest, at = append(rest, boxes[i]), append(at, i)
		}
	}
	if len(rest) == 0 {
		return lines, nil
	}
	read, err := m.Recognize(g, rest)
	if err != nil {
		return nil, err
	}
	for k, i := range at {
		lines[i] = read[k]
	}
	return lines, nil
}

// layerLines gives every box the words whose centre lies in it, from left to right. The characters of a word get
// evenly spaced positions, which the line splitting needs. A box without a word gets no text.
func (m *Model) layerLines(boxes []Box, words []docparser.LayerWord) []Line {
	in := make([][]docparser.LayerWord, len(boxes))
	for _, w := range words {
		if strings.TrimSpace(w.Text) == "" {
			continue
		}
		x, y := (w.X0+w.X1)/2, (w.Y0+w.Y1)/2
		best, dist := -1, math.Inf(1)
		for i, b := range boxes { // boxes of neighbouring lines may overlap: the nearer middle wins
			if x < b.X0 || x > b.X1 || y < b.Y0 || y > b.Y1 {
				continue
			}
			if d := math.Abs(y - (b.Y0+b.Y1)/2); d < dist {
				best, dist = i, d
			}
		}
		if best >= 0 {
			in[best] = append(in[best], w)
		}
	}
	ids := m.charIDs()
	lines := make([]Line, len(boxes))
	for i, b := range boxes {
		lines[i].Box = b
		if len(in[i]) == 0 {
			continue
		}
		slices.SortStableFunc(in[i], func(a, b docparser.LayerWord) int {
			switch {
			case a.X0 < b.X0:
				return -1
			case a.X0 > b.X0:
				return 1
			}
			return 0
		})
		l := &lines[i]
		l.Conf = 1
		for k, w := range in[i] {
			// Small capitals come as a word per letter size ("T", "EK"): without a gap they are one word.
			if k > 0 && w.X0-in[i][k-1].X1 > wordGap*(b.Y1-b.Y0) {
				l.Toks = append(l.Toks, Tok{spaceID, w.X0})
			}
			rs := []rune(norm.NFC.String(strings.TrimSpace(w.Text))) // "ş" may be an "s" and a cedilla
			for j, r := range rs {
				id, ok := ids[string(r)]
				if !ok {
					id = ids["?"] // only the layout sees these characters
				}
				l.Toks = append(l.Toks, Tok{id, w.X0 + (float64(j)+0.5)*(w.X1-w.X0)/float64(len(rs))})
			}
		}
		l.Text = m.decodeToks(l.Toks)
	}
	return lines
}

// charIDs maps the characters of the vocabulary to their class ids.
func (m *Model) charIDs() map[string]int64 {
	ids := make(map[string]int64, len(m.chars))
	for i, c := range m.chars {
		if _, ok := ids[c]; !ok {
			ids[c] = int64(i + 1)
		}
	}
	return ids
}
