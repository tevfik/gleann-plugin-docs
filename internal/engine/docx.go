package engine

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ExtractDocx reads word/document.xml from a .docx file and produces Markdown.
func ExtractDocx(filePath string) (string, error) { return extractDocx(newOutBudget(), filePath) }

func extractDocx(ob *outBudget, filePath string) (string, error) {
	r, err := zip.OpenReader(filePath)
	if err != nil {
		return "", fmt.Errorf("open docx zip: %w", err)
	}
	defer r.Close()

	files := map[string]*zip.File{}
	for _, f := range r.File {
		files[f.Name] = f
	}
	budget := newZipBudget()
	docPart := "word/document.xml"
	if files[docPart] == nil { // Word on the web writes word/document2.xml
		for _, target := range readRels(budget, files["_rels/.rels"]) {
			if p := resolvePart("", target); path.Dir(p) == "word" && files[p] != nil {
				docPart = p
			}
		}
	}
	docFile := files[docPart]
	if docFile == nil {
		return "", fmt.Errorf("word/document.xml not found in %s", filepath.Base(filePath))
	}
	rels := readRels(budget, files["word/_rels/"+path.Base(docPart)+".rels"])
	// part finds "word/styles.xml", or the numbered name the relationships give it.
	part := func(name string) *zip.File {
		if f := files["word/"+name+".xml"]; f != nil {
			return f
		}
		for _, target := range rels {
			p := resolvePart(docPart, target)
			if strings.TrimRight(strings.TrimSuffix(path.Base(p), ".xml"), "0123456789") == name {
				return files[p]
			}
		}
		return nil
	}

	var styles map[string]int
	if stylesFile := part("styles"); stylesFile != nil {
		if rc, err := openEntry(budget, stylesFile); err == nil {
			styles = parseHeadingStyles(rc)
			rc.Close()
		}
	}

	notes := docxNotes{}
	for _, kind := range []string{"footnote", "endnote"} {
		if err := notes.read(budget, part(kind+"s"), kind); err != nil {
			return "", fmt.Errorf("%ss: %w", kind, err)
		}
	}

	rc, err := openEntry(budget, docFile)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", docPart, err)
	}
	defer rc.Close()

	return parseDocumentXML(ob, rc, styles, mediaNames(rels, docPart, "word/media"), notes)
}

// docxNotes holds the text of the footnotes and endnotes by kind and id ("footnote 2").
type docxNotes map[string]string

func (n docxNotes) read(budget *zipBudget, f *zip.File, kind string) error {
	if f == nil {
		return nil
	}
	rc, err := openEntry(budget, f)
	if err != nil {
		return err
	}
	defer rc.Close()
	dec := xml.NewDecoder(rc)
	var text strings.Builder
	key, inT := "", false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch e := tok.(type) {
		case xml.StartElement:
			switch {
			case docxOldContent(e.Name.Local):
				if err := dec.Skip(); err != nil {
					return err
				}
			case e.Name.Local == kind:
				key = noteKey(kind, e)
				text.Reset()
			case e.Name.Local == "t":
				inT = true
			case e.Name.Local == "noBreakHyphen":
				text.WriteString("-")
			case e.Name.Local == "tab", e.Name.Local == "br", e.Name.Local == "cr":
				text.WriteString(" ")
			}
		case xml.EndElement:
			switch e.Name.Local {
			case "t":
				inT = false
			case "p":
				text.WriteString(" ")
			case kind:
				if t := strings.Join(strings.Fields(text.String()), " "); t != "" {
					n[key] = t
				}
			}
		case xml.CharData:
			if inT {
				text.Write(e)
			}
		}
	}
}

func noteKey(kind string, e xml.StartElement) string {
	for _, a := range e.Attr {
		if a.Name.Local == "id" {
			return kind + " " + a.Value
		}
	}
	return kind
}

// docxOldContent reports an element that holds what tracked changes replaced:
// text at the place it was moved from, or the properties before a change.
func docxOldContent(name string) bool {
	return name == "moveFrom" || strings.HasSuffix(name, "PrChange")
}

// mediaNames maps relationship ids to the base names of the pictures they point
// to under mediaDir ("rId5" -> "image1.png").
func mediaNames(rels map[string]string, part, mediaDir string) map[string]string {
	out := map[string]string{}
	for id, target := range rels {
		if p := resolvePart(part, target); path.Dir(p) == mediaDir {
			out[id] = path.Base(p)
		}
	}
	return out
}

var (
	headingNameRe = regexp.MustCompile(`^(?:heading|başlık|baslik)\s*(\d)$`)
	// Localized style ids look like "Heading1" / "Balk1" (Turkish "Başlık 1").
	headingIDRe = regexp.MustCompile(`(?i)^(?:heading|balk|başlık|baslik)(\d)$`)
)

// headingLevelFromName maps a style name to a Markdown heading level. Word
// stores localized style ids ("Balk1") but the style *name* in styles.xml stays
// in the canonical form ("heading 1"). Levels beyond Markdown's sixth clamp
// to 6; a name that is not a heading returns 0.
func headingLevelFromName(name string) int {
	n := strings.ToLower(strings.TrimSpace(name))
	if m := headingNameRe.FindStringSubmatch(n); m != nil {
		if lvl, _ := strconv.Atoi(m[1]); lvl >= 1 {
			return clampHeadingLevel(lvl)
		}
	}
	if n == "title" {
		return 1
	}
	return 0
}

// parseHeadingStyles returns styleId -> heading level (1..6) from styles.xml.
// Templates often have styles of their own for headings: such a style is a
// heading because it is based on one or because it has an outline level. The
// outline level 9 means body text and wins over the base style (Word's own
// "TOC Heading" uses it). A style known not to be a heading has the level 0.
func parseHeadingStyles(r io.Reader) map[string]int {
	type style struct {
		base    string
		level   int // from the name
		outline int // -1: not set
	}
	styles := map[string]*style{}
	dec := xml.NewDecoder(r)
	var cur *style
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch e := tok.(type) {
		case xml.StartElement:
			if e.Name.Local == "style" {
				cur = &style{outline: -1}
				for _, a := range e.Attr {
					if a.Name.Local == "styleId" {
						styles[a.Value] = cur
					}
				}
				continue
			}
			if cur == nil {
				continue
			}
			switch val := attrVal(e); e.Name.Local {
			case "name":
				cur.level = headingLevelFromName(val)
			case "basedOn":
				cur.base = val
			case "outlineLvl":
				if n, err := strconv.Atoi(val); err == nil && n >= 0 {
					cur.outline = n
				}
			}
		case xml.EndElement:
			if e.Name.Local == "style" {
				cur = nil
			}
		}
	}
	out := map[string]int{}
	for id, st := range styles {
		// The steps are limited: a damaged file can have styles based on each other.
		for steps := 0; st != nil && steps < 20; steps++ {
			if st.level > 0 {
				out[id] = st.level
				break
			}
			if st.outline >= 0 {
				out[id] = 0
				if st.outline < 9 {
					out[id] = clampHeadingLevel(st.outline + 1)
				}
				break
			}
			st = styles[st.base]
		}
	}
	return out
}

type docxPara struct {
	text    strings.Builder
	heading int
	list    bool
	listLvl int
	pics    []string // pictures anchored in the paragraph (base names under word/media)
}

type docxTable struct {
	rows    [][]string
	cur     []string
	cell    []string
	depth   int
	span    int // columns the current cell covers
	inCell  bool
	maxCols int
	pics    []string // pictures inside the table, placed after it
}

// parseDocumentXML converts word/document.xml to Markdown. Pictures whose
// relationship id is in pics leave an image marker where they stand, so the
// text read from them can be put back at that place (placeImageTexts).
func parseDocumentXML(ob *outBudget, r io.Reader, styles map[string]int, pics map[string]string, notes docxNotes) (string, error) {
	decoder := xml.NewDecoder(r)

	sb := newMDBuilderOn(ob)
	var paras []*docxPara
	var tbl *docxTable // outermost table; nested tables are flattened into the cell
	var inT bool
	prevWasList := false
	var alt altContent
	var noteList []string // the notes referred to, in order
	noteNo := map[string]int{}
	var padBytes int64 // columns added for merged cells, charged like the padding of a sheet
	maxBytes := ob.remaining()

	writeBlock := func(s string) {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(s)
		prevWasList = false
	}

	emitPics := func(names []string) {
		for _, n := range names {
			writeBlock(imageMarker(n))
		}
	}

	emitPara := func(p *docxPara) {
		text := strings.TrimSpace(p.text.String())
		if tbl != nil && tbl.inCell {
			if text != "" {
				tbl.cell = append(tbl.cell, text)
			}
			tbl.pics = append(tbl.pics, p.pics...)
			return
		}
		defer emitPics(p.pics)
		if text == "" {
			return
		}
		switch {
		case p.heading > 0:
			writeBlock(strings.Repeat("#", p.heading) + " " + text)
		case p.list:
			item := strings.Repeat("  ", p.listLvl) + "- " + text
			if prevWasList {
				sb.WriteString("\n" + item)
			} else {
				writeBlock(item)
			}
			prevWasList = true
		default:
			writeBlock(text)
		}
	}

	flushTable := func(t *docxTable) error {
		defer emitPics(t.pics)
		if len(t.rows) == 0 {
			return nil
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		prevWasList = false
		return writeTable(sb, t.rows, remainingBudget(sb), tableOpts{})
	}

	cur := func() *docxPara {
		if len(paras) == 0 {
			return nil
		}
		return paras[len(paras)-1]
	}

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		switch elem := token.(type) {
		case xml.StartElement:
			if skipped, err := alt.start(decoder, elem.Name.Local); err != nil {
				return "", err
			} else if skipped {
				continue
			}
			if docxOldContent(elem.Name.Local) {
				if err := decoder.Skip(); err != nil {
					return "", err
				}
				continue
			}
			switch elem.Name.Local {
			case "tbl":
				if tbl == nil {
					tbl = &docxTable{depth: 1}
				} else {
					tbl.depth++
				}
			case "tr":
				if tbl != nil && tbl.depth == 1 {
					tbl.cur = nil
				}
			case "tc":
				if tbl != nil && tbl.depth == 1 {
					tbl.inCell = true
					tbl.cell = nil
					tbl.span = 1
				}
			case "gridSpan", "gridBefore":
				// A merged cell covers several columns, a row may start in a later one:
				// without them the cells that follow stand under the wrong header.
				if tbl != nil && tbl.depth == 1 {
					n, _ := strconv.Atoi(attrVal(elem))
					n = min(max(n, 0), docxMaxSpan)
					if padBytes += int64(n) * xlsxPadCost; padBytes > maxBytes {
						return "", fmt.Errorf("%w: merged table cells exceed %d bytes (GLEANN_DOCS_MAX_MARKDOWN_BYTES)", ErrTooLarge, maxBytes)
					}
					if tbl.inCell {
						tbl.span = max(n, 1)
					} else if elem.Name.Local == "gridBefore" {
						tbl.cur = append(tbl.cur, make([]string, n)...)
					}
				}
			case "p":
				paras = append(paras, &docxPara{})
			case "pStyle":
				if p := cur(); p != nil {
					for _, a := range elem.Attr {
						if a.Name.Local != "val" {
							continue
						}
						if lvl, ok := styles[a.Value]; ok {
							p.heading = lvl
						} else if lvl := headingLevelFromName(a.Value); lvl > 0 {
							p.heading = lvl
						} else if m := headingIDRe.FindStringSubmatch(a.Value); m != nil {
							lvl, _ := strconv.Atoi(m[1])
							p.heading = clampHeadingLevel(lvl)
						}
					}
				}
			case "outlineLvl":
				if p := cur(); p != nil && p.heading == 0 {
					for _, a := range elem.Attr {
						if a.Name.Local == "val" {
							// Word outline levels 0..8 are headings 1..9 (9 is
							// body text); deeper than Markdown's sixth clamps to 6.
							if n, err := strconv.Atoi(a.Value); err == nil && n >= 0 && n < 9 {
								p.heading = clampHeadingLevel(n + 1)
							}
						}
					}
				}
			case "numPr":
				if p := cur(); p != nil {
					p.list = true
				}
			case "numId":
				if p := cur(); p != nil && attrVal(elem) == "0" { // numbering taken off
					p.list = false
				}
			case "ilvl":
				if p := cur(); p != nil {
					for _, a := range elem.Attr {
						if a.Name.Local == "val" {
							n, _ := strconv.Atoi(a.Value)
							p.listLvl = clampListLevel(n)
						}
					}
				}
			case "t":
				inT = true
			case "noBreakHyphen":
				if p := cur(); p != nil {
					p.text.WriteString("-")
				}
			case "footnoteReference", "endnoteReference":
				key := noteKey(strings.TrimSuffix(elem.Name.Local, "Reference"), elem)
				if p := cur(); p != nil && notes[key] != "" {
					if noteNo[key] == 0 {
						noteList = append(noteList, key)
						noteNo[key] = len(noteList)
					}
					fmt.Fprintf(&p.text, "[^%d]", noteNo[key])
				}
			case "blip", "imagedata":
				// a:blip r:embed (DrawingML) or v:imagedata r:id (VML)
				if p := cur(); p != nil {
					for _, a := range elem.Attr {
						if a.Name.Local != "embed" && a.Name.Local != "id" {
							continue
						}
						if n, ok := pics[a.Value]; ok {
							p.pics = append(p.pics, n)
							alt.found()
						}
					}
				}
			case "tab", "br", "cr":
				if p := cur(); p != nil {
					p.text.WriteString(" ")
				}
			}

		case xml.EndElement:
			alt.end(elem.Name.Local)
			switch elem.Name.Local {
			case "t":
				inT = false
			case "p":
				if len(paras) > 0 {
					p := paras[len(paras)-1]
					paras = paras[:len(paras)-1]
					emitPara(p)
				}
			case "tc":
				if tbl != nil && tbl.depth == 1 {
					cell := strings.Join(tbl.cell, "<br>")
					cell = strings.ReplaceAll(cell, "|", "\\|")
					if len(tbl.cur)+tbl.span > maxTableCols {
						return "", fmt.Errorf("%w: a table row has more than %d cells", ErrCorruptInput, maxTableCols)
					}
					tbl.cur = append(append(tbl.cur, cell), make([]string, tbl.span-1)...)
					tbl.inCell = false
				}
			case "tr":
				if tbl != nil && tbl.depth == 1 && len(tbl.cur) > 0 {
					if len(tbl.cur) > tbl.maxCols {
						tbl.maxCols = len(tbl.cur)
					}
					tbl.rows = append(tbl.rows, tbl.cur)
				}
			case "tbl":
				if tbl != nil {
					tbl.depth--
					if tbl.depth == 0 {
						err := flushTable(tbl)
						tbl = nil
						if err != nil {
							return "", err
						}
					}
				}
			}

		case xml.CharData:
			// Only w:t carries visible text; w:delText (tracked deletions) and
			// w:instrText (field codes) are separate elements and are ignored.
			if inT {
				if p := cur(); p != nil {
					p.text.Write(elem)
					alt.found()
				}
			}
		}
	}

	for i, key := range noteList {
		writeBlock(fmt.Sprintf("[^%d]: %s", i+1, notes[key]))
	}

	if err := sb.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}

// docxMaxSpan is the most columns a Word table has.
const docxMaxSpan = 63

// attrVal returns the w:val attribute of e.
func attrVal(e xml.StartElement) string {
	for _, a := range e.Attr {
		if a.Name.Local == "val" {
			return a.Value
		}
	}
	return ""
}
