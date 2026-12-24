package engine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	nethtml "golang.org/x/net/html"
)

// ExtractHTMLFile reads an HTML file and converts its readable content to clean Markdown.
func ExtractHTMLFile(filePath string) (string, error) {
	return extractHTMLFile(newOutBudget(), filePath)
}

func extractHTMLFile(ob *outBudget, filePath string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("read html file %s: %w", filepath.Base(filePath), err)
	}
	return extractHTML(ob, strings.NewReader(htmlText(data)))
}

var (
	// emptyElementRe matches an element without content in the short XML form, <title/>.
	emptyElementRe = regexp.MustCompile(`<([A-Za-z][A-Za-z0-9:._-]*)((?:\s+[^\s=<>/"']+(?:\s*=\s*(?:"[^"]*"|'[^']*'))?)*)\s*/>`)
	htmlVoid       = regexp.MustCompile(`^(?i:area|base|br|col|embed|hr|img|input|link|meta|param|source|track|wbr)$`)
)

// htmlText decodes an HTML or XHTML document. The HTML parser does not know the
// short form of an empty element: after <title/> or <script src="x"/> it takes
// the rest of the document for the title or the script. In XML documents such
// elements are written out.
func htmlText(data []byte) string {
	text := decodeText(data, htmlCharset(data))
	if !strings.HasPrefix(strings.TrimSpace(text), "<?xml") {
		return text
	}
	return emptyElementRe.ReplaceAllStringFunc(text, func(m string) string {
		name := emptyElementRe.FindStringSubmatch(m)[1]
		if htmlVoid.MatchString(name) {
			return m
		}
		return strings.TrimSuffix(m, "/>") + "></" + name + ">"
	})
}

// ExtractHTML parses HTML from an io.Reader and converts it to Markdown.
func ExtractHTML(r io.Reader) (string, error) { return extractHTML(newOutBudget(), r) }

// extractHTML converts r drawing every buffer (document, list item, cell, link
// and quote fragments) on ob. The converted text is charged to ob on return.
func extractHTML(ob *outBudget, r io.Reader) (string, error) {
	doc, err := nethtml.Parse(r)
	if err != nil {
		// The parser refuses hostile input (e.g. nesting deeper than 512
		// open elements): that is a client error (422), not a server failure.
		return "", fmt.Errorf("%w: parse html: %w", ErrCorruptInput, err)
	}

	sb := newMDBuilderOn(ob)
	var failed error
	conv := &htmlConverter{
		buf: sb,
		err: &failed,
	}
	conv.walk(doc)
	if failed != nil {
		return "", failed
	}
	if err := sb.Err(); err != nil {
		return "", err
	}

	res := cleanMarkdown(sb.String())
	sb.Discard()
	if err := chargeText(ob, res); err != nil {
		return "", err
	}
	return res, nil
}

type htmlConverter struct {
	err       *error // first table error, shared with nested converters
	buf       *mdBuilder
	inPre     bool
	inCell    bool // inside a table cell: a table in it becomes plain text
	listStack []listState
}

type listState struct {
	ordered bool
	index   int
}

func (c *htmlConverter) walk(n *nethtml.Node) {
	if n == nil {
		return
	}
	// After the first refusal (budget or table size) nothing more is rendered.
	if c.buf.ob.stickyErr() != nil || (c.err != nil && *c.err != nil) {
		return
	}

	switch n.Type {
	case nethtml.DocumentNode:
		c.walkChildren(n)
		return

	case nethtml.TextNode:
		text := n.Data
		if !c.inPre {
			// Normalize whitespace in non-pre text
			text = normalizeWhitespace(text)
		}
		c.buf.WriteString(text) // the parser has resolved the entities
		return

	case nethtml.ElementNode:
		tag := strings.ToLower(n.Data)

		// Elements to skip completely
		switch tag {
		case "script", "style", "head", "noscript", "svg", "iframe":
			return
		}

		// Handle headings
		if len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6' {
			if isBlank(n) { // an anchor written as an empty heading
				return
			}
			level := int(tag[1] - '0')
			c.ensureNewline()
			c.buf.WriteString(strings.Repeat("#", level) + " ")
			c.walkChildren(n)
			c.buf.WriteString("\n\n")
			return
		}

		switch tag {
		case "p":
			c.ensureNewline()
			c.walkChildren(n)
			c.buf.WriteString("\n\n")

		case "br":
			c.buf.WriteString("\n")

		case "hr":
			c.ensureNewline()
			c.buf.WriteString("---\n\n")

		case "strong", "b":
			c.emphasis(n, "**")

		case "em", "i":
			c.emphasis(n, "*")

		case "del", "s", "strike":
			c.emphasis(n, "~~")

		case "code":
			if c.inPre {
				c.walkChildren(n)
			} else {
				c.buf.WriteString("`")
				c.walkChildren(n)
				c.buf.WriteString("`")
			}

		case "pre":
			c.ensureNewline()
			c.buf.WriteString("```\n")
			c.inPre = true
			c.walkChildren(n)
			c.inPre = false
			c.ensureNewline()
			c.buf.WriteString("```\n\n")

		case "blockquote":
			c.ensureNewline()
			inner := newMDBuilderOn(c.buf.ob)
			innerConv := &htmlConverter{err: c.err, buf: inner, inPre: c.inPre, inCell: c.inCell}
			innerConv.walkChildren(n)
			lines := strings.Split(strings.TrimSpace(inner.String()), "\n")
			inner.Discard()
			for _, line := range lines {
				c.buf.WriteString("> " + line + "\n")
			}
			c.buf.WriteString("\n")

		case "ul":
			c.ensureNewline()
			c.listStack = append(c.listStack, listState{ordered: false})
			c.walkChildren(n)
			c.listStack = c.listStack[:len(c.listStack)-1]
			c.buf.WriteString("\n")

		case "ol":
			c.ensureNewline()
			c.listStack = append(c.listStack, listState{ordered: true, index: 1})
			c.walkChildren(n)
			c.listStack = c.listStack[:len(c.listStack)-1]
			c.buf.WriteString("\n")

		case "li":
			indent := strings.Repeat("  ", clampListLevel(len(c.listStack)-1))
			prefix := "- "
			if len(c.listStack) > 0 && c.listStack[len(c.listStack)-1].ordered {
				curr := &c.listStack[len(c.listStack)-1]
				prefix = fmt.Sprintf("%d. ", curr.index)
				curr.index++
			}
			c.ensureNewline()
			c.buf.WriteString(indent + prefix)
			itemBuf := newMDBuilderOn(c.buf.ob)
			itemConv := &htmlConverter{err: c.err, buf: itemBuf, inPre: c.inPre, inCell: c.inCell, listStack: c.listStack}
			itemConv.walkChildren(n)
			item := strings.TrimSpace(itemBuf.String())
			itemBuf.Discard()
			c.buf.WriteString(item + "\n")

		case "a":
			href := getAttr(n, "href")
			linkText := newMDBuilderOn(c.buf.ob)
			textConv := &htmlConverter{err: c.err, buf: linkText, inPre: c.inPre, inCell: c.inCell}
			textConv.walkChildren(n)
			txt := strings.TrimSpace(linkText.String())
			linkText.Discard()
			if href != "" && txt != "" {
				c.buf.WriteString(fmt.Sprintf("[%s](%s)", txt, href))
			} else if txt != "" {
				c.buf.WriteString(txt)
			}

		case "img":
			src := getAttr(n, "src")
			alt := getAttr(n, "alt")
			if alt == "" {
				alt = "image"
			}
			if src != "" {
				c.buf.WriteString(fmt.Sprintf("![%s](%s)", alt, src))
			}

		case "table":
			c.ensureNewline()
			c.renderTable(n)
			c.buf.WriteString("\n\n")

		case "div", "section", "article", "main", "header", "footer", "nav", "aside", "address", "center",
			"figure", "figcaption", "dl", "dt", "dd", "form", "fieldset", "legend", "details", "summary", "option":
			// Blocks start on a line of their own; as inline text their words ran together.
			c.ensureNewline()
			c.walkChildren(n)
			c.ensureNewline()

		default:
			c.walkChildren(n)
		}
	}
}

func (c *htmlConverter) emphasis(n *nethtml.Node, mark string) {
	if isBlank(n) {
		c.walkChildren(n)
		return
	}
	c.buf.WriteString(mark)
	c.walkChildren(n)
	c.buf.WriteString(mark)
}

// isBlank reports an element without text or pictures.
func isBlank(n *nethtml.Node) bool {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		switch {
		case ch.Type == nethtml.TextNode && strings.TrimSpace(ch.Data) != "":
			return false
		case ch.Type == nethtml.ElementNode && (ch.Data == "img" || !isBlank(ch)):
			return false
		}
	}
	return true
}

func (c *htmlConverter) walkChildren(n *nethtml.Node) {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.walk(ch)
	}
}

func (c *htmlConverter) ensureNewline() {
	s := c.buf.String()
	if len(s) > 0 && !strings.HasSuffix(s, "\n") {
		c.buf.WriteString("\n")
	}
}

// Limits of HTML itself for the columns and rows one cell covers.
const (
	maxHTMLColspan = 1000
	maxHTMLRowspan = 65534
)

func (c *htmlConverter) renderTable(tableNode *nethtml.Node) {
	for ch := tableNode.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == nethtml.ElementNode && ch.Data == "caption" {
			c.walkChildren(ch)
			c.buf.WriteString("\n\n")
		}
	}
	if !c.inCell && isLayoutTable(tableNode) {
		eachRow(tableNode, func(tr *nethtml.Node) bool {
			for _, cell := range rowCells(tr) {
				c.ensureNewline()
				c.walkChildren(cell)
				c.buf.WriteString("\n\n")
			}
			return c.buf.ob.stickyErr() == nil
		}, nil)
		return
	}

	var rows [][]string
	held := 0              // cell text kept in rows, charged until the table is written
	below := map[int]int{} // column -> rows a cell further up still covers (rowspan)
	charge := func(n int) bool {
		if c.buf.ob.take(n) != nil {
			return false
		}
		held += n
		return true
	}
	eachRow(tableNode, func(tr *nethtml.Node) bool {
		var row []string
		covered := func() bool { // step over columns covered from above
			for below[len(row)] > 0 {
				if below[len(row)]--; !charge(xlsxPadCost) {
					return false
				}
				row = append(row, "")
			}
			return true
		}
		cells := rowCells(tr)
		for _, cell := range cells {
			cellBuf := newMDBuilderOn(c.buf.ob)
			cellConv := &htmlConverter{err: c.err, buf: cellBuf, inCell: true}
			cellConv.walkChildren(cell)
			// In markdown table cells, replace newlines and pipes
			cellText := strings.TrimSpace(cellBuf.String())
			cellBuf.Discard()
			colspan, rowspan := spanAttr(cell, "colspan", maxHTMLColspan), spanAttr(cell, "rowspan", maxHTMLRowspan)
			if !covered() || !charge(len(cellText)+(colspan-1)*xlsxPadCost) {
				return false
			}
			cellText = strings.ReplaceAll(cellText, "|", "\\|")
			cellText = strings.ReplaceAll(cellText, "\n", " ")
			for i := range colspan {
				if rowspan > 1 {
					below[len(row)] = rowspan - 1
				}
				if i > 0 {
					cellText = ""
				}
				row = append(row, cellText)
			}
		}
		for col, n := range below { // columns after the last cell
			if n > 0 && col >= len(row) {
				below[col]--
			}
		}
		if len(cells) > 0 {
			rows = append(rows, row)
		}
		return true
	}, func() { clear(below) })
	c.buf.ob.give(held)

	if len(rows) == 0 || c.buf.ob.stickyErr() != nil {
		return
	}
	if c.inCell { // a Markdown cell holds no table
		for _, row := range rows {
			for i, cell := range row {
				if i > 0 {
					c.buf.WriteString(" / ")
				}
				c.buf.WriteString(strings.ReplaceAll(cell, "\\|", "|"))
			}
			c.buf.WriteString("\n")
		}
		return
	}

	// Pad, project and render through the shared table writer.
	if err := writeTable(c.buf, rows, remainingBudget(c.buf), tableOpts{trailingNewline: true}); err != nil {
		if errors.Is(err, ErrTooLarge) {
			c.buf.ob.setStickyErr(err) // sticky: the rest of the conversion is refused too
		}
		if c.err != nil && *c.err == nil {
			*c.err = err
		}
	}
}

// eachRow calls fn with the rows of a table, not those of tables inside it,
// until it returns false; group is called at the start of each row group.
func eachRow(n *nethtml.Node, fn func(tr *nethtml.Node) bool, group func()) bool {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type != nethtml.ElementNode || ch.Data == "table" {
			continue
		}
		if ch.Data == "tr" {
			if !fn(ch) {
				return false
			}
			continue
		}
		if group != nil && (ch.Data == "thead" || ch.Data == "tbody" || ch.Data == "tfoot") {
			group()
		}
		if !eachRow(ch, fn, group) {
			return false
		}
	}
	return true
}

func rowCells(tr *nethtml.Node) []*nethtml.Node {
	var cells []*nethtml.Node
	for ch := tr.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == nethtml.ElementNode && (ch.Data == "td" || ch.Data == "th") {
			cells = append(cells, ch)
		}
	}
	return cells
}

// isLayoutTable reports a table that only places content, as mails and old web
// pages do: one that says so, or one with a single column that holds a table.
func isLayoutTable(table *nethtml.Node) bool {
	switch strings.ToLower(getAttr(table, "role")) {
	case "presentation", "none":
		return true
	}
	single := eachRow(table, func(tr *nethtml.Node) bool { return len(rowCells(tr)) <= 1 }, nil)
	return single && holdsTable(table)
}

func holdsTable(n *nethtml.Node) bool {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == nethtml.ElementNode && (ch.Data == "table" || holdsTable(ch)) {
			return true
		}
	}
	return false
}

func spanAttr(n *nethtml.Node, key string, limit int) int {
	v, err := strconv.Atoi(strings.TrimSpace(getAttr(n, key)))
	if err != nil {
		return 1
	}
	return min(max(v, 1), limit)
}

func getAttr(n *nethtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func normalizeWhitespace(s string) string {
	words := strings.Fields(s)
	if len(words) == 0 {
		if s != "" {
			return " "
		}
		return ""
	}
	res := strings.Join(words, " ")
	// Any white space counts, a no-break space as well: "Price:&nbsp;<b>12</b>".
	if r, _ := utf8.DecodeRuneInString(s); unicode.IsSpace(r) {
		res = " " + res
	}
	if r, _ := utf8.DecodeLastRuneInString(s); unicode.IsSpace(r) {
		res += " "
	}
	return res
}

func cleanMarkdown(md string) string {
	lines := strings.Split(md, "\n")
	var result []string
	emptyCount := 0

	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			emptyCount++
			if emptyCount <= 1 {
				result = append(result, "")
			}
		} else {
			emptyCount = 0
			result = append(result, trimmed)
		}
	}

	return strings.TrimSpace(strings.Join(result, "\n"))
}
