package indra

import (
	"context"
	"errors"
	"image"
	"log"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

const (
	// DeskewEnv set to 0 switches the skew correction off.
	DeskewEnv = "GLEANN_INDRA_DESKEW"
	// TimingsEnv set to 1 logs the stage times of each page.
	TimingsEnv = "GLEANN_INDRA_TIMINGS"
)

// Parser converts page images to Markdown with the Indra models. A page is
// read by one call at a time; the ONNX sessions use the thread count given to
// Open.
type Parser struct {
	m             *Model
	mu            sync.Mutex
	KeepFurniture bool
	// NoDeskew skips the skew search and the page turn (default from GLEANN_INDRA_DESKEW=0).
	NoDeskew bool
	// LogTimings logs the stage times of each page (default from GLEANN_INDRA_TIMINGS=1).
	LogTimings bool

	idleTimer *time.Timer // unloads the sessions an outage opened, after FallbackIdle without a page
	idleGen   int
	closed    bool

	lastImg  image.Image // the image readCached read last, and its page (LayoutBlocks, then ReadRegion)
	lastPage *page
}

// NewParser opens the model directory.
func NewParser(dir string, threads int) (*Parser, error) {
	return NewParserWith(dir, threads, Options{})
}

// Remote returns the stages that run on an inference server, or nil when every stage is local.
func (p *Parser) Remote() *docparser.Remote {
	if p == nil || p.m.rem == nil {
		return nil
	}
	return p.m.rem.r
}

// Fallback reports the infer_fallback mode and whether the local models for the stages that run on the server are
// installed (the files and ONNX Runtime), without reading or downloading anything.
func (p *Parser) Fallback() docparser.FallbackStatus {
	r := p.Remote()
	if r == nil {
		return docparser.FallbackStatus{}
	}
	st := docparser.FallbackStatus{Mode: r.Fallback()}
	if st.Mode != docparser.FallbackLocal {
		return st
	}
	var remote []string
	for _, s := range docparser.IndraStages {
		if r.Has(s) {
			remote = append(remote, s)
		}
	}
	st.Missing = docparser.FallbackMissing(p.m.dir, FallbackSpecs(remote), true)
	st.Ready = len(st.Missing) == 0
	return st
}

// NewParserWith is NewParser with options (stages on an inference server).
func NewParserWith(dir string, threads int, opt Options) (*Parser, error) {
	m, err := OpenWith(dir, threads, opt)
	if err != nil {
		return nil, err
	}
	return &Parser{m: m, NoDeskew: os.Getenv(DeskewEnv) == "0", LogTimings: os.Getenv(TimingsEnv) == "1"}, nil
}

// errParserClosed is what a page that waited for the parser's lock while Close ran gets: the sessions are gone.
var errParserClosed = errors.New("the Indra parser is closed (the plugin is shutting down)")

// Close releases the ONNX sessions, once the page being read is done.
func (p *Parser) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.lastImg, p.lastPage = nil, nil
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	p.m.Close()
	return nil
}

// scheduleUnload (the caller holds p.mu, after a page) arms the timer that closes the local sessions an outage
// opened once FallbackIdle has passed without a page. A page that starts first makes the timer do nothing: the
// timer takes p.mu and checks that no page ran since.
func (p *Parser) scheduleUnload() {
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	p.idleGen++
	r := p.Remote()
	idle := r.FallbackIdle()
	if idle <= 0 || p.closed || !p.m.fallbackLoaded() {
		return
	}
	gen := p.idleGen
	p.idleTimer = time.AfterFunc(idle, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if gen == p.idleGen && !p.closed {
			p.m.closeFallback()
			p.idleTimer = nil
		}
	})
}

// page is the assembled result for one page.
type page struct {
	lines  []rline
	layout *Layout
	blocks []pageBlock
	skew   float64 // degrees the page was turned to level its rows; boxes are on the turned page
	w, h   int     // size of the page (the turned one is the same size)
	conf   float32 // how well the most line-like lines read (sampleConf)
	chars  int     // characters in lines that read well (readChars)
}

func (p *Parser) read(ctx context.Context, img image.Image) (*page, error) {
	t0 := time.Now()
	return p.readGray(ctx, FromImage(img), t0)
}

// readGray reads the page g; t0 is when the work on it began (for the timings).
func (p *Parser) readGray(ctx context.Context, g *Gray, t0 time.Time) (*page, error) {
	p.m.ctx = ctx // the caller holds p.mu: one page at a time
	defer p.scheduleUnload()
	skew := 0.0
	if !p.NoDeskew {
		if a := EstimateSkew(g); math.Abs(a) >= deskewMin {
			g, skew = RotatePage(g, a), a
		}
	}
	t1 := time.Now()
	boxes, err := p.m.Detect(g)
	t2 := time.Now()
	if err != nil {
		return nil, err
	}
	if p.LogTimings {
		defer func() {
			log.Printf("[indra] page %dx%d: gray+deskew %v (%.1f deg), detect %v (%d lines), recognise+order %v",
				g.W, g.H, t1.Sub(t0).Round(time.Millisecond), skew, t2.Sub(t1).Round(time.Millisecond), len(boxes),
				time.Since(t2).Round(time.Millisecond))
		}()
	}
	if len(boxes) == 0 {
		return &page{layout: &Layout{}, skew: skew, w: g.W, h: g.H}, nil
	}
	rec, err := p.m.Recognize(g, boxes)
	if err != nil {
		return nil, err
	}
	raw := make([]rline, len(rec))
	for i, l := range rec {
		raw[i] = rline{box: [4]float64{l.Box.X0, l.Box.Y0, l.Box.X1, l.Box.Y1}, text: l.Text, conf: l.Conf, toks: l.Toks}
	}
	var split []rline
	for i, cuts := range p.m.gutterCuts(raw) {
		split = append(split, p.m.splitLine(raw[i], splitGap, cuts)...)
	}
	lines := p.m.tidyLines(split)
	lay, err := p.m.ReadingOrder(g, toLines(lines))
	if err != nil {
		return nil, err
	}
	pg := &page{lines: lines, layout: lay, skew: skew, w: g.W, h: g.H, conf: sampleConf(rec), chars: readChars(rec)}
	if len(lines) >= 2 {
		pg.blocks = pageBlocks(lines, lay)
	}
	return pg, nil
}

func toLines(ls []rline) []Line {
	out := make([]Line, len(ls))
	for i, l := range ls {
		out[i] = Line{Box: Box{X0: l.box[0], Y0: l.box[1], X1: l.box[2], Y1: l.box[3]}, Text: l.text, Conf: l.conf}
	}
	return out
}

// ParsePage returns the Markdown of one page image.
func (p *Parser) ParsePage(ctx context.Context, img image.Image) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return "", errParserClosed
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	t0 := time.Now()
	g := FromImage(img)
	pg, err := p.readGray(ctx, g, t0)
	if err != nil {
		return "", err
	}
	if !p.NoDeskew && pg.conf < docparser.TurnReads { // the right way up in nearly every scan: then nothing is tried
		turn, err := p.pageTurn(ctx, g, pg.conf)
		if err != nil {
			return "", err
		}
		if turn != 0 {
			turned, err := p.readGray(ctx, g.turn(turn), time.Now())
			if err != nil {
				return "", err
			}
			if turned.chars > pg.chars { // else a sideways stamp or axis title spoke for the page
				pg = turned
			}
		}
	}
	if len(pg.lines) < 2 {
		var t []string
		for _, l := range pg.lines {
			t = append(t, l.text)
		}
		return strings.Join(t, "\n"), nil
	}
	var parts []string
	for _, b := range pg.blocks {
		if s := p.m.blockMarkdown(pg.lines, b, p.KeepFurniture); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// TableBoxes returns the table regions of the page in image pixels.
func (p *Parser) TableBoxes(ctx context.Context, img image.Image) ([]image.Rectangle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg, err := p.readCached(ctx, img)
	if err != nil {
		return nil, err
	}
	var out []image.Rectangle
	for _, b := range pg.blocks {
		if b.Class == ClsTable && len(b.Lines) > 1 {
			bx := b.Box
			if pg.skew != 0 { // back on the page as given
				bx = unrotateBox(bx, pg.skew, pg.w, pg.h)
			}
			out = append(out, image.Rect(int(bx[0]), int(bx[1]), int(bx[2]+0.5), int(bx[3]+0.5)))
		}
	}
	return out, nil
}

// LayoutBlocks returns Indra's blocks of the page (the order model's grouping of the lines) in image pixels, so
// the reader can find regions without text-layer words (text in pictures on digital pages); ReadRegion then
// answers from the same reading of the image instead of reading it again.
func (p *Parser) LayoutBlocks(img image.Image) ([]docparser.BoundingBox, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg, err := p.readCached(context.Background(), img)
	if err != nil {
		return nil, err
	}
	var out []docparser.BoundingBox
	for _, b := range pg.blocks {
		bx := b.Box
		if pg.skew != 0 {
			bx = unrotateBox(bx, pg.skew, pg.w, pg.h)
		}
		t := docparser.TypeText
		if b.Class == ClsTable {
			t = docparser.TypeTable
		}
		out = append(out, docparser.BoundingBox{Rect: image.Rect(int(bx[0]), int(bx[1]), int(math.Ceil(bx[2])), int(math.Ceil(bx[3]))), Type: t, Confidence: 1})
	}
	return out, nil
}

// ReadRegion returns the text of the lines whose centre lies in rect (image pixels), in reading order.
func (p *Parser) ReadRegion(ctx context.Context, img image.Image, rect image.Rectangle) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg, err := p.readCached(ctx, img)
	if err != nil {
		return "", err
	}
	var parts []string
	var order []int
	if pg.layout != nil {
		order = pg.layout.Order
	}
	if len(order) != len(pg.lines) {
		order = make([]int, len(pg.lines))
		for i := range order {
			order[i] = i
		}
	}
	for _, i := range order {
		l := pg.lines[i]
		bx := l.box
		if pg.skew != 0 {
			bx = unrotateBox(bx, pg.skew, pg.w, pg.h)
		}
		if image.Pt(int((bx[0]+bx[2])/2), int((bx[1]+bx[3])/2)).In(rect) && strings.TrimSpace(l.text) != "" {
			parts = append(parts, l.text)
		}
	}
	return strings.Join(parts, "\n"), nil
}

// readCached reads img once for TableBoxes, LayoutBlocks and the ReadRegion calls that follow them (p.mu held).
// Only the last image is kept: the reader asks about one digital page at a time per parser.
func (p *Parser) readCached(ctx context.Context, img image.Image) (*page, error) {
	if p.closed {
		return nil, errParserClosed
	}
	if p.lastImg == img && p.lastPage != nil {
		return p.lastPage, nil
	}
	pg, err := p.read(ctx, img)
	if err != nil {
		return nil, err
	}
	p.lastImg, p.lastPage = img, pg
	return pg, nil
}
