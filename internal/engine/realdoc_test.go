package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/tiff"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
)

const wns = `xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"`

func docxParts(body string) map[string]string {
	return map[string]string{"word/document.xml": `<w:document ` + wns + `><w:body>` + body + `</w:body></w:document>`}
}

func mustConvert(t *testing.T, path string) string {
	t.Helper()
	md, err := convertFile(t, path)
	if err != nil {
		t.Fatal(err)
	}
	return md
}

func TestDocxMergedCellsKeepTheirColumns(t *testing.T) {
	tc := func(text, pr string) string {
		return `<w:tc><w:tcPr>` + pr + `</w:tcPr><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:tc>`
	}
	md := mustConvert(t, writeZip(t, "a.docx", docxParts(`<w:tbl>`+
		`<w:tr>`+tc("Region", "")+tc("Sales", `<w:gridSpan w:val="2"/>`)+tc("Note", "")+`</w:tr>`+
		`<w:tr>`+tc("North", "")+tc("5", `<w:tcPrChange><w:tcPr><w:gridSpan w:val="3"/></w:tcPr></w:tcPrChange>`)+tc("6", "")+tc("storm", "")+`</w:tr>`+
		`<w:tr><w:trPr><w:gridBefore w:val="1"/></w:trPr>`+tc("7", "")+tc("8", "")+tc("late", "")+`</w:tr></w:tbl>`)))
	want := "| Region | Sales |  | Note |\n| --- | --- | --- | --- |\n| North | 5 | 6 | storm |\n|  | 7 | 8 | late |"
	if md != want {
		t.Errorf("got\n%s\nwant\n%s", md, want)
	}
}

func TestDocxNotesAreKept(t *testing.T) {
	parts := docxParts(`<w:p><w:r><w:t>See</w:t></w:r><w:r><w:endnoteReference w:id="1"/></w:r><w:r><w:t> and</w:t></w:r><w:r><w:footnoteReference w:id="2"/></w:r></w:p>`)
	parts["word/footnotes.xml"] = `<w:footnotes ` + wns + `><w:footnote w:id="0"><w:p/></w:footnote><w:footnote w:id="2"><w:p><w:r><w:t>foot text</w:t></w:r></w:p></w:footnote></w:footnotes>`
	parts["word/endnotes.xml"] = `<w:endnotes ` + wns + `><w:endnote w:id="1"><w:p><w:r><w:t>end text</w:t></w:r></w:p></w:endnote></w:endnotes>`
	if md, want := mustConvert(t, writeZip(t, "a.docx", parts)), "See[^1] and[^2]\n\n[^1]: end text\n\n[^2]: foot text"; md != want {
		t.Errorf("got %q, want %q", md, want)
	}
	parts["word/footnotes.xml"] = `<w:footnotes `
	if md, err := convertFile(t, writeZip(t, "a.docx", parts)); !errors.Is(err, ErrCorruptInput) {
		t.Errorf("damaged footnotes: %q, %v", md, err)
	}
}

func TestDocxTrackedChangesHyphensAndLists(t *testing.T) {
	md := mustConvert(t, writeZip(t, "a.docx", docxParts(
		`<w:p><w:moveFrom w:id="1"><w:r><w:t>Moved.</w:t></w:r></w:moveFrom></w:p><w:p><w:r><w:t>Middle.</w:t></w:r></w:p>`+
			`<w:p><w:moveTo w:id="2"><w:r><w:t>Moved.</w:t></w:r></w:moveTo></w:p>`+
			`<w:p><w:pPr><w:pPrChange w:id="3"><w:pPr><w:pStyle w:val="Heading1"/></w:pPr></w:pPrChange></w:pPr><w:r><w:t>Body now</w:t></w:r></w:p>`+
			`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="0"/></w:numPr></w:pPr><w:r><w:t>e</w:t><w:noBreakHyphen/><w:t>mail</w:t></w:r></w:p>`)))
	if want := "Middle.\n\nMoved.\n\nBody now\n\ne-mail"; md != want {
		t.Errorf("got %q, want %q", md, want)
	}
}

// Word on the web numbers the parts of a document it has saved.
func TestDocxMainPartByRelationship(t *testing.T) {
	parts := map[string]string{
		"_rels/.rels":                   `<Relationships><Relationship Id="rId2" Target="docProps/core.xml"/><Relationship Id="rId1" Target="word/document2.xml"/></Relationships>`,
		"docProps/core.xml":             `<x/>`,
		"word/_rels/document2.xml.rels": `<Relationships><Relationship Id="rId1" Target="styles2.xml"/></Relationships>`,
		"word/styles2.xml":              `<w:styles ` + wns + `><w:style w:styleId="B1"><w:name w:val="heading 2"/></w:style></w:styles>`,
		"word/document2.xml":            docxParts(`<w:p><w:pPr><w:pStyle w:val="B1"/></w:pPr><w:r><w:t>Title</w:t></w:r></w:p>`)["word/document.xml"],
	}
	if md := mustConvert(t, writeZip(t, "a.docx", parts)); md != "## Title" {
		t.Errorf("got %q", md)
	}
}

// Slides whose relationship id does not start with "rId" went missing.
func TestPPTXSlidesWithOtherRelationshipIDs(t *testing.T) {
	const ns = `xmlns:p="p" xmlns:a="a" xmlns:r="r"`
	parts := map[string]string{
		"ppt/presentation.xml":            `<p:presentation ` + ns + `><p:sldIdLst><p:sldId id="256" r:id="rId2"/><p:sldId id="257" r:id="R9f3a"/></p:sldIdLst></p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<Relationships><Relationship Id="rId2" Target="slides/slide2.xml"/><Relationship Id="R9f3a" Target="slides/slide1.xml"/></Relationships>`,
	}
	for i, text := range []string{"second", "first"} {
		parts[fmt.Sprintf("ppt/slides/slide%d.xml", i+1)] = `<p:sld ` + ns + `><p:sp><a:p><a:r><a:t>` + text + `</a:t></a:r></a:p></p:sp></p:sld>`
	}
	if md, want := mustConvert(t, writeZip(t, "a.pptx", parts)), "## Slide 1\n\nfirst\n\n## Slide 2\n\nsecond"; md != want {
		t.Errorf("got %q, want %q", md, want)
	}
}

func TestXLSXEscapedCharacters(t *testing.T) {
	parts := xlsxParts(`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="inlineStr"><is><t>a_x005F_x000D_b</t><rPh sb="0" eb="1"><t>hint</t></rPh></is></c><c r="C1" t="str"><v>x_y_x12_</v></c></row>`)
	parts["xl/sharedStrings.xml"] = "<sst><si><t>one_x000D_\ntwo</t></si></sst>"
	if md := mustConvert(t, writeZip(t, "a.xlsx", parts)); !strings.Contains(md, "| one<br>two | a_x000D_b | x_y_x12_ |") {
		t.Errorf("got %q", md)
	}
}

func htmlMD(t *testing.T, s string) string {
	t.Helper()
	md, err := ExtractHTML(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return md
}

func TestHTMLBlocksEntitiesAndSpaces(t *testing.T) {
	for in, want := range map[string]string{
		`<div>One</div><div>Two</div><dl><dt>Term</dt><dd>Meaning</dd></dl><section>End</section>`: "One\nTwo\nTerm\nMeaning\nEnd",
		`<p>Price:&nbsp;<b>12</b>&nbsp;TL</p>`:                                                     "Price: **12** TL",
		`<p>write &amp;lt;b&amp;gt;</p>`:                                                           "write &lt;b&gt;",
		`<h2 id="x"></h2><p>a<i></i>b</p>`:                                                         "ab",
	} {
		if md := htmlMD(t, in); md != want {
			t.Errorf("%s: got %q, want %q", in, md, want)
		}
	}
}

func TestHTMLTableSpansCaptionAndNesting(t *testing.T) {
	md := htmlMD(t, `<table><caption>Table 1</caption><thead><tr><th rowspan="2">Region</th><th colspan="2">Sales</th></tr><tr><th>Q1</th><th>Q2</th></tr></thead>`+
		`<tbody><tr><td>North</td><td>1</td><td>2</td></tr></tbody></table>`)
	if want := "Table 1\n\n| Region | Sales |  |\n| --- | --- | --- |\n|  | Q1 | Q2 |\n| North | 1 | 2 |"; md != want {
		t.Errorf("spans: got\n%s", md)
	}
	inner := `<table><tr><th>Item</th><th>Price</th></tr><tr><td>Pen</td><td>3</td></tr></table>`
	if md, want := htmlMD(t, `<table><tr><td><p>Hello</p>`+inner+`</td></tr></table>`), "Hello\n\n| Item | Price |\n| --- | --- |\n| Pen | 3 |"; md != want {
		t.Errorf("layout table: got\n%s", md)
	}
	if md, want := htmlMD(t, `<table><tr><td>a</td><td>`+inner+`</td></tr></table>`), "| a | Item / Price Pen / 3 |\n| --- | --- |"; md != want {
		t.Errorf("nested table: got\n%s", md)
	}
}

// Spans cost the author a few bytes and the reader a column each.
func TestHTMLSpansAreBounded(t *testing.T) {
	t.Setenv("GLEANN_DOCS_MAX_MARKDOWN_BYTES", "100000")
	_, err := ExtractHTML(strings.NewReader("<table>" + strings.Repeat(`<tr><td colspan="99999" rowspan="99999">x</td></tr>`, 5000) + "</table>"))
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func epubParts(chapters ...string) map[string]string {
	parts := map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="c.opf"/></rootfiles></container>`,
	}
	var items, spine string
	for i, c := range chapters {
		items += fmt.Sprintf(`<item id="i%d" href="c%d.xhtml"/>`, i, i)
		spine += fmt.Sprintf(`<itemref idref="i%d"/>`, i)
		parts[fmt.Sprintf("c%d.xhtml", i)] = c
	}
	parts["c.opf"] = `<package><manifest>` + items + `</manifest><spine>` + spine + `</spine></package>`
	return parts
}

func TestEPUBEmptyElementsDoNotSwallowTheChapter(t *testing.T) {
	const x = `<?xml version="1.0" encoding="utf-8"?><html xmlns="http://www.w3.org/1999/xhtml">`
	md := mustConvert(t, writeZip(t, "a.epub", epubParts(
		x+`<head><title/></head><body><p>ALPHA</p></body></html>`,
		x+`<head><script src="a>b.js" type="text/javascript" /></head><body><p>BETA<br/>x</p></body></html>`,
		x+`<body><h1 id="a"/><p>GAMMA <i/>tail</p></body></html>`)))
	if want := "ALPHA\n\n---\n\nBETA\nx\n\n---\n\nGAMMA tail"; md != want {
		t.Errorf("got %q, want %q", md, want)
	}
}

func TestEPUBChapterEncodingAndEncryption(t *testing.T) {
	const latin5 = "<?xml version=\"1.0\" encoding=\"iso-8859-9\"?><html><body><p>\xdei\xfeli</p></body></html>"
	if md := mustConvert(t, writeZip(t, "a.epub", epubParts(latin5))); md != "Şişli" {
		t.Errorf("got %q, want Şişli", md)
	}
	parts := epubParts("<html><body><p>text</p></body></html>", "\x8f\x01\xc2noise")
	enc := `<encryption><EncryptedData><CipherData><CipherReference URI="%s"/></CipherData></EncryptedData></encryption>`
	parts["META-INF/encryption.xml"] = fmt.Sprintf(enc, "c1.xhtml")
	if md, err := convertFile(t, writeZip(t, "a.epub", parts)); !errors.Is(err, ErrCorruptInput) {
		t.Errorf("encrypted chapter: %q, %v", md, err)
	}
	parts["META-INF/encryption.xml"] = fmt.Sprintf(enc, "font.otf")
	if _, err := convertFile(t, writeZip(t, "a.epub", parts)); err != nil {
		t.Errorf("encrypted font: %v", err)
	}
}

// A chapter that could not be read was left out of the book without a word.
func TestEPUBUnreadableChapterFailsTheFile(t *testing.T) {
	md, err := convertFile(t, writeZip(t, "a.epub", epubParts("<p>one</p>", strings.Repeat("<div>", 600)+"two")))
	if !errors.Is(err, ErrCorruptInput) {
		t.Errorf("got %q, %v; want ErrCorruptInput", md, err)
	}
}

// sizeReader is a page parser that answers with the size of the picture it got.
type sizeReader struct{ pageParser }

func (sizeReader) ParsePage(_ context.Context, img image.Image) (string, error) {
	return fmt.Sprintf("%dx%d", img.Bounds().Dx(), img.Bounds().Dy()), nil
}

// multiTIFF joins one-page TIFF files (little endian) into one; page i is marked
// as a reduced copy when preview says so.
func multiTIFF(t *testing.T, sizes []image.Point) []byte {
	t.Helper()
	var out []byte
	link := 4 // where the offset of the next directory goes
	for _, s := range sizes {
		var b bytes.Buffer
		if err := tiff.Encode(&b, solid(s.X, s.Y), nil); err != nil {
			t.Fatal(err)
		}
		page := b.Bytes()
		base := uint32(len(out))
		le := binary.LittleEndian
		dir := le.Uint32(page[4:])
		n := int(le.Uint16(page[dir:]))
		for i := range n { // offsets in the directory move with the page
			e := page[int(dir)+2+12*i:]
			size := map[uint16]uint32{2: 1, 3: 2, 4: 4, 5: 8}[le.Uint16(e[2:])] * le.Uint32(e[4:])
			if tag := le.Uint16(e); size > 4 || tag == 273 {
				le.PutUint32(e[8:], le.Uint32(e[8:])+base)
			}
		}
		out = append(out, page...)
		if base > 0 {
			le.PutUint32(out[link:], base+dir)
		}
		link = int(base+dir) + 2 + 12*n
	}
	return out
}

func TestTIFFReadsEveryPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fax.tif")
	if err := os.WriteFile(path, multiTIFF(t, []image.Point{{40, 30}, {50, 20}, {60, 10}}), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &EIFDoclingEngine{hybrid: sizeReader{}}
	md, pages, err := e.Convert(t.Context(), path)
	if err != nil || pages != 3 || md != "40x30\n\n50x20\n\n60x10" {
		t.Errorf("got %q, %d pages, %v", md, pages, err)
	}
	md, _, err = e.Convert(WithPageMarks(t.Context()), path)
	if err != nil || !strings.Contains(md, docMark(3)+"\n\n60x10") {
		t.Errorf("with page marks: %q, %v", md, err)
	}
}

func docMark(n int) string { return fmt.Sprintf("--- Page %d ---", n) }

// A phone stores the picture as the sensor saw it and notes the turn in EXIF.
func TestJPEGIsTurnedUpright(t *testing.T) {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, solid(64, 48), nil); err != nil {
		t.Fatal(err)
	}
	exif := []byte("\xff\xe1\x00\x22Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	path := filepath.Join(t.TempDir(), "a.jpg")
	if err := os.WriteFile(path, append(append([]byte("\xff\xd8"), exif...), b.Bytes()[2:]...), 0o600); err != nil {
		t.Fatal(err)
	}
	md, _, err := (&EIFDoclingEngine{hybrid: sizeReader{}}).Convert(t.Context(), path)
	if err != nil || md != "48x64" {
		t.Errorf("got %q, %v; want 48x64", md, err)
	}
}

// pdftotext gives the size of a page with /Rotate 90 before the turn.
func TestBBoxScaleOfTurnedPage(t *testing.T) {
	pg := bboxPage{Width: 792, Height: 612}
	if s := bboxScale(pg, image.Rect(0, 0, 1275, 1650)); s < 2.08 || s > 2.09 {
		t.Errorf("turned page: scale %v, want 150/72", s)
	}
	if s := bboxScale(pg, image.Rect(0, 0, 1650, 1275)); s < 2.08 || s > 2.09 {
		t.Errorf("upright page: scale %v, want 150/72", s)
	}
}

// With the real models: a scan tilted by 4 degrees lost most of its lines.
func TestTiltedScanIsRead(t *testing.T) {
	e := engineWithHybrid(t)
	page, err := decodeImage(filepath.Join("..", "docparser", "testdata", "page.png"))
	if err != nil {
		t.Fatal(err)
	}
	g := indra.RotatePage(indra.FromImage(page), 4)
	tmp, cleanup, err := writeTempPNG(&image.Gray{Pix: g.Pix, Stride: g.W, Rect: image.Rect(0, 0, g.W, g.H)})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	md, err := e.convertPage(t.Context(), tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"warehouse received three shipments", "Deliveries were on time", "Washer"} {
		if !strings.Contains(docparser.NormalizeText(md), docparser.NormalizeText(want)) {
			t.Errorf("output lacks %q:\n%s", want, md)
		}
	}
}
