package engine

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func convertFile(t *testing.T, path string) (string, error) {
	t.Helper()
	t.Setenv("PATH", t.TempDir()) // no anydoc: the native extractors
	t.Setenv("HOME", t.TempDir())
	md, _, err := (&EIFDoclingEngine{}).Convert(t.Context(), path)
	return md, err
}

func xlsxParts(sheet string) map[string]string {
	return map[string]string{
		"xl/workbook.xml":            `<workbook xmlns:r="r"><sheets><sheet name="A" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<worksheet><sheetData>` + sheet + `</sheetData></worksheet>`,
		"xl/sharedStrings.xml":       `<sst><si><t>Name</t></si><si><t>Ali</t></si></sst>`,
	}
}

// A damaged part must fail the file. It used to succeed with the numbers of the
// strings in the cells, or without the sheet or slide.
func TestDamagedOfficePartsFailTheFile(t *testing.T) {
	const ok = `<row r="1"><c r="A1" t="s"><v>0</v></c></row><row r="2"><c r="A2" t="s"><v>1</v></c></row>`
	with := func(name, body string) map[string]string {
		m := maps.Clone(xlsxParts(ok))
		m[name] = body
		return m
	}
	slide := `<p:sld xmlns:p="p" xmlns:a="a"><p:sp><a:p><a:r><a:t>text</a:t></a:r></a:p></p:sp></p:sld>`
	for name, c := range map[string]struct {
		file  string
		parts map[string]string
	}{
		"cut shared strings":     {"a.xlsx", with("xl/sharedStrings.xml", `<sst><si><t>Name</t></si><si><t>A`)},
		"string number too high": {"a.xlsx", with("xl/sharedStrings.xml", `<sst><si><t>Name</t></si></sst>`)},
		"cut sheet":              {"a.xlsx", with("xl/worksheets/sheet1.xml", `<worksheet><sheetData>`+ok)},
		"cut slide":              {"a.pptx", map[string]string{"ppt/slides/slide1.xml": slide, "ppt/slides/slide2.xml": slide[:60]}},
		"cut document":           {"a.docx", map[string]string{"word/document.xml": `<w:document xmlns:w="w"><w:body><w:p>`}},
	} {
		t.Run(name, func(t *testing.T) {
			if md, err := convertFile(t, writeZip(t, c.file, c.parts)); !errors.Is(err, ErrCorruptInput) {
				t.Errorf("md = %q, err = %v; want ErrCorruptInput", md, err)
			}
		})
	}
	if md, err := convertFile(t, writeZip(t, "a.xlsx", xlsxParts(ok))); err != nil || !strings.Contains(md, "| Ali |") {
		t.Errorf("intact workbook: %q, %v", md, err)
	}
}

func TestXLSXDatesAreISO(t *testing.T) {
	parts := xlsxParts(`<row r="1"><c r="A1" s="1"><v>45678</v></c><c r="B1" s="2"><v>45678.5</v></c><c r="C1" s="3"><v>1.0833333333333333</v></c>` +
		`<c r="D1"><v>45678</v></c><c r="E1" s="4"><v>0.10000000000000001</v></c><c r="F1" s="1" t="str"><v>n/a</v></c><c r="G1" s="99"><v>7</v></c></row>`)
	parts["xl/styles.xml"] = `<styleSheet><numFmts><numFmt numFmtId="164" formatCode="dd/mm/yyyy\ hh:mm"/><numFmt numFmtId="165" formatCode="[h]:mm"/></numFmts>` +
		`<cellStyleXfs><xf numFmtId="14"/><xf numFmtId="14"/></cellStyleXfs>` +
		`<cellXfs><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="164"/><xf numFmtId="165"/><xf numFmtId="2"/></cellXfs></styleSheet>`
	md, err := convertFile(t, writeZip(t, "a.xlsx", parts))
	want := "| 2025-01-21 | 2025-01-21 12:00:00 | 26:00:00 | 45678 | 0.10000000000000001 | n/a | 7 |"
	if err != nil || !strings.Contains(md, want) {
		t.Errorf("md = %q, err = %v; want %s", md, err, want)
	}
	parts["xl/workbook.xml"] = strings.Replace(parts["xl/workbook.xml"], "<sheets>", `<workbookPr date1904="1"/><sheets>`, 1)
	if md, err := convertFile(t, writeZip(t, "a.xlsx", parts)); err != nil || !strings.Contains(md, "| 2029-01-22 |") {
		t.Errorf("1904 dates: %q, %v", md, err)
	}
}

func TestEPUBChapterNamesAreURLs(t *testing.T) {
	page := func(s string) string { return "<html><body><p>" + s + "</p></body></html>" }
	md, err := convertFile(t, writeZip(t, "a.epub", map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="OEBPS/c.opf"/></rootfiles></container>`,
		"OEBPS/c.opf": `<package><manifest><item id="a" href="b%C3%B6l%C3%BCm%201.xhtml"/><item id="b" href="two.xhtml#start"/><item id="c" href="100%.xhtml"/></manifest>` +
			`<spine><itemref idref="a"/><itemref idref="b"/><itemref idref="c"/></spine></package>`,
		"OEBPS/bölüm 1.xhtml": page("first"),
		"OEBPS/two.xhtml":     page("second"),
		"OEBPS/100%.xhtml":    page("third"),
	}))
	if err != nil || md != "first\n\n---\n\nsecond\n\n---\n\nthird" {
		t.Errorf("md = %q, err = %v", md, err)
	}
}

// Word writes a text box twice, for new and for old readers.
func TestAlternateContentIsReadOnce(t *testing.T) {
	alt := func(choice, fallback string) string {
		return `<mc:AlternateContent><mc:Choice Requires="wps">` + choice + `</mc:Choice><mc:Fallback>` + fallback + `</mc:Fallback></mc:AlternateContent>`
	}
	box := func(s string) string {
		return `<w:txbxContent><w:p><w:r><w:t>` + s + `</w:t></w:r></w:p></w:txbxContent>`
	}
	md, err := convertFile(t, writeZip(t, "a.docx", map[string]string{"word/document.xml": `<w:document xmlns:w="w" xmlns:mc="mc"><w:body>` +
		`<w:p><w:r><w:t>before</w:t></w:r></w:p><w:p><w:r>` + alt(box("BOX"), box("BOX")) + `</w:r></w:p>` +
		`<w:p><w:r>` + alt(`<w:drawing/>`, box("ONLY OLD")) + `</w:r></w:p><w:p><w:r><w:t>after</w:t></w:r></w:p></w:body></w:document>`}))
	if err != nil || md != "before\n\nBOX\n\nONLY OLD\n\nafter" {
		t.Errorf("docx: %q, %v", md, err)
	}
	sp := `<p:sp><a:p><a:r><a:t>FORMULA</a:t></a:r></a:p></p:sp>`
	md, err = convertFile(t, writeZip(t, "a.pptx", map[string]string{
		"ppt/slides/slide1.xml": `<p:sld xmlns:p="p" xmlns:a="a" xmlns:mc="mc">` + alt(sp, sp) + `</p:sld>`}))
	if err != nil || strings.Count(md, "FORMULA") != 1 {
		t.Errorf("pptx: %q, %v", md, err)
	}
}

func TestTextEncodings(t *testing.T) {
	const word = "Şişli ğı İzmir"
	cp1254 := "\xdei\xfeli \xf0\xfd \xddzmir"
	for _, c := range []struct{ name, file, data, env, want string }{
		{"utf-8", "a.txt", word, "", word},
		{"utf-8 with a mark", "a.csv", "\xef\xbb\xbf" + word, "", word},
		{"utf-16le", "a.txt", "\xff\xfe\x5e\x01a\x00", "", "Şa"},
		{"utf-16be", "a.txt", "\xfe\xff\x01\x5e\x00a", "", "Şa"},
		{"windows-1254", "a.csv", cp1254, "", word},
		{"another fallback", "a.md", "\xa3\xf3d\xbc", "iso-8859-2", "Łódź"},
		{"unknown fallback", "a.md", cp1254, "klingon", word},
		{"utf-8 with one bad byte", "a.txt", word + "\xff", "", word + "\uFFFD"},
		{"html declares its encoding", "a.html", "<html><head><meta charset=\"windows-1251\"></head><body><p>\xcc\xe8\xf0</p></body></html>", "", "Мир"},
		{"html declares nothing", "a.html", "<html><body><p>" + cp1254 + "</p></body></html>", "", word},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(TextEncodingEnv, c.env)
			p := filepath.Join(t.TempDir(), c.file)
			if err := os.WriteFile(p, []byte(c.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if md, err := convertFile(t, p); err != nil || md != c.want {
				t.Errorf("md = %q, err = %v; want %q", md, err, c.want)
			}
		})
	}
}
