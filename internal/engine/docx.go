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

	var docFile, stylesFile, relsFile *zip.File
	for _, f := range r.File {
		switch f.Name {
		case "word/document.xml":
			docFile = f
		case "word/styles.xml":
			stylesFile = f
		case "word/_rels/document.xml.rels":
			relsFile = f
		}
	}
	if docFile == nil {
		return "", fmt.Errorf("word/document.xml not found in %s", filepath.Base(filePath))
	}

	budget := newZipBudget()
	var styles map[string]int
	if stylesFile != nil {
		if rc, err := openEntry(budget, stylesFile); err == nil {
			styles = parseHeadingStyles(rc)
			rc.Close()
		}
	}

	rc, err := openEntry(budget, docFile)
	if err != nil {
		return "", fmt.Errorf("open word/document.xml: %w", err)
	}
	defer rc.Close()

	return parseDocumentXML(ob, rc, styles, mediaNames(readRels(budget, relsFile), "word/document.xml", "word/media"))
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
func parseHeadingStyles(r io.Reader) map[string]int {
	out := map[string]int{}
	dec := xml.NewDecoder(r)
	var curID string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch e := tok.(type) {
		case xml.StartElement:
			switch e.Name.Local {
			case "style":
				curID = ""
				for _, a := range e.Attr {
					if a.Name.Local == "styleId" {
						curID = a.Value
					}
				}
			case "name":
				if curID == "" {
					continue
				}
				for _, a := range e.Attr {
					if a.Name.Local == "val" {
						if lvl := headingLevelFromName(a.Value); lvl > 0 {
							out[curID] = lvl
						}
					}
				}
			}
		case xml.EndElement:
			if e.Name.Local == "style" {
				curID = ""
			}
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
	inCell  bool
	maxCols int
	pics    []string // pictures inside the table, placed after it
}

// parseDocumentXML converts word/document.xml to Markdown. Pictures whose
// relationship id is in pics leave an image marker where they stand, so the
// text read from them can be put back at that place (placeImageTexts).
func parseDocumentXML(ob *outBudget, r io.Reader, styles map[string]int, pics map[string]string) (string, error) {
	decoder := xml.NewDecoder(r)

	sb := newMDBuilderOn(ob)
	var paras []*docxPara
	var tbl *docxTable // outermost table; nested tables are flattened into the cell
	var inT bool
	prevWasList := false
	var alt altContent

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
					if len(tbl.cur) >= maxTableCols {
						return "", fmt.Errorf("%w: a table row has more than %d cells", ErrCorruptInput, maxTableCols)
					}
					tbl.cur = append(tbl.cur, cell)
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

	if err := sb.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}
