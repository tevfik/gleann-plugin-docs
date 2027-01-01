package engine

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ExtractXLSX extracts tables from a .xlsx spreadsheet and returns Markdown tables.
func ExtractXLSX(filePath string) (string, int, error) {
	return extractXLSX(newOutBudget(), filePath)
}

func extractXLSX(ob *outBudget, filePath string) (string, int, error) {
	r, err := zip.OpenReader(filePath)
	if err != nil {
		return "", 0, fmt.Errorf("open xlsx zip: %w", err)
	}
	defer r.Close()

	files := map[string]*zip.File{}
	for _, f := range r.File {
		files[filepath.ToSlash(f.Name)] = f
	}

	budget := newZipBudget()
	var sharedStrings []string
	if f := files["xl/sharedStrings.xml"]; f != nil {
		var err error
		// Half a table would put the wrong text, or a bare index, into cells.
		sharedStrings, err = readSharedStrings(budget, f)
		if err != nil {
			return "", 0, fmt.Errorf("shared strings: %w", err)
		}
	}
	formats, err := readCellFormats(budget, files["xl/styles.xml"], files["xl/workbook.xml"])
	if err != nil {
		return "", 0, fmt.Errorf("number formats: %w", err)
	}

	sheets := orderedSheets(budget, files)
	if len(sheets) == 0 {
		return "", 0, fmt.Errorf("no worksheets found in xlsx")
	}

	sb := newMDBuilderOn(ob)
	for i, sh := range sheets {
		sheetMD, err := parseWorksheet(budget, ob, files[sh.path], sharedStrings, formats)
		if err != nil { // a sheet that cannot be read must not go missing silently
			return "", 0, fmt.Errorf("%s: %w", path.Base(sh.path), err)
		}
		if strings.TrimSpace(sheetMD) == "" {
			continue
		}
		name := sh.name
		if name == "" {
			name = fmt.Sprintf("Sheet %d", i+1)
		}
		fmt.Fprintf(sb, "## %s\n\n%s\n\n", name, sheetMD)
		if err := sb.Err(); err != nil {
			return "", 0, err
		}
	}

	return strings.TrimSpace(sb.String()), len(sheets), nil
}

type xlsxSheet struct {
	name string
	path string
}

// orderedSheets returns worksheets in workbook order with their real names,
// falling back to numerically sorted file names when workbook.xml is unusable.
func orderedSheets(budget *zipBudget, files map[string]*zip.File) []xlsxSheet {
	var out []xlsxSheet
	seen := map[string]bool{}

	if wb := files["xl/workbook.xml"]; wb != nil {
		rels := map[string]string{}
		if rf := files["xl/_rels/workbook.xml.rels"]; rf != nil {
			if rc, err := openEntry(budget, rf); err == nil {
				dec := xml.NewDecoder(rc)
				for {
					tok, err := dec.Token()
					if err != nil {
						break
					}
					if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "Relationship" {
						var id, target string
						for _, a := range se.Attr {
							switch a.Name.Local {
							case "Id":
								id = a.Value
							case "Target":
								target = a.Value
							}
						}
						rels[id] = target
					}
				}
				rc.Close()
			}
		}
		if rc, err := openEntry(budget, wb); err == nil {
			dec := xml.NewDecoder(rc)
			for {
				tok, err := dec.Token()
				if err != nil {
					break
				}
				if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "sheet" {
					var name, rid string
					for _, a := range se.Attr {
						switch a.Name.Local {
						case "name":
							name = a.Value
						case "id": // r:id
							rid = a.Value
						}
					}
					target := rels[rid]
					if target == "" {
						continue
					}
					p := strings.TrimPrefix(target, "/")
					if !strings.HasPrefix(target, "/") {
						p = path.Join("xl", target)
					}
					// The same worksheet listed twice is read (and printed) once.
					if files[p] != nil && !seen[p] {
						seen[p] = true
						out = append(out, xlsxSheet{name: name, path: p})
					}
				}
			}
			rc.Close()
		}
	}
	if len(out) > 0 {
		return out
	}

	var nums []int
	byNum := map[int]string{}
	for name := range files {
		if strings.HasPrefix(name, "xl/worksheets/sheet") && strings.HasSuffix(name, ".xml") {
			n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "xl/worksheets/sheet"), ".xml"))
			nums = append(nums, n)
			byNum[n] = name
		}
	}
	sort.Ints(nums)
	for _, n := range nums {
		out = append(out, xlsxSheet{path: byNum[n]})
	}
	return out
}

// readSharedStrings returns one entry per <si>. A single <si> may hold several
// rich-text runs (<r><t>..</t></r>) which must be concatenated, and phonetic
// hints (<rPh>) which must be skipped; appending per <t> shifts every index.
func readSharedStrings(budget *zipBudget, f *zip.File) ([]string, error) {
	rc, err := openEntry(budget, f)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	decoder := xml.NewDecoder(rc)
	var list []string
	var inSI, inText bool
	phonetic := 0
	var current strings.Builder

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return list, err
		}

		switch elem := tok.(type) {
		case xml.StartElement:
			switch elem.Name.Local {
			case "si":
				inSI = true
				current.Reset()
			case "rPh":
				phonetic++
			case "t":
				inText = true
			}
		case xml.EndElement:
			switch elem.Name.Local {
			case "si":
				inSI = false
				list = append(list, unescapeST(current.String()))
			case "rPh":
				phonetic--
			case "t":
				inText = false
			}
		case xml.CharData:
			if inSI && inText && phonetic == 0 {
				current.Write(elem)
			}
		}
	}

	return list, nil
}

// readCellFormats reads the number formats of the cell styles, and from the
// workbook whether its dates count from 1904. Missing parts mean no dates.
func readCellFormats(budget *zipBudget, styles, workbook *zip.File) (*cellFormats, error) {
	out := &cellFormats{formats: map[uint16]string{}}
	each := func(f *zip.File, fn func(name string, start bool, attr func(string) string)) error {
		if f == nil {
			return nil
		}
		rc, err := openEntry(budget, f)
		if err != nil {
			return err
		}
		defer rc.Close()
		dec := xml.NewDecoder(rc)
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
				fn(e.Name.Local, true, func(name string) string {
					for _, a := range e.Attr {
						if a.Name.Local == name {
							return a.Value
						}
					}
					return ""
				})
			case xml.EndElement:
				fn(e.Name.Local, false, nil)
			}
		}
	}
	inCellXfs := false
	if err := each(styles, func(name string, start bool, attr func(string) string) {
		switch {
		case name == "cellXfs":
			inCellXfs = start
		case !start:
		case name == "numFmt":
			if id, err := strconv.ParseUint(attr("numFmtId"), 10, 16); err == nil {
				out.formats[uint16(id)] = attr("formatCode")
			}
		case name == "xf" && inCellXfs:
			id, _ := strconv.ParseUint(attr("numFmtId"), 10, 16)
			out.xfFormat = append(out.xfFormat, uint16(id))
		}
	}); err != nil {
		return nil, err
	}
	err := each(workbook, func(name string, start bool, attr func(string) string) {
		if start && name == "workbookPr" {
			v := attr("date1904")
			out.date1904 = v == "1" || v == "true"
		}
	})
	return out, err
}

// Excel's limits: columns A..XFD and 1,048,576 rows. A reference beyond them
// is not a real workbook, and honouring it would pad every row to that column.
const (
	maxXLSXCols = 16384
	maxXLSXRows = 1048576
	// xlsxPadCost is charged per cell (padding included) against the Markdown
	// cap while a sheet is read: a string header plus its separator.
	xlsxPadCost = 16
)

// colIndex converts the column letters of a cell reference ("AB12") to a
// zero-based index. It returns -1 when the reference has no letters.
func colIndex(ref string) int {
	n := 0
	for _, c := range ref {
		if n > 1<<24 { // far past XFD; stop before the product overflows
			return n
		}
		switch {
		case c >= 'A' && c <= 'Z':
			n = n*26 + int(c-'A') + 1
		case c >= 'a' && c <= 'z':
			n = n*26 + int(c-'a') + 1
		default:
			return n - 1
		}
	}
	return n - 1
}

func parseWorksheet(budget *zipBudget, ob *outBudget, f *zip.File, sharedStrings []string, formats *cellFormats) (string, error) {
	rc, err := openEntry(budget, f)
	if err != nil {
		return "", err
	}
	defer rc.Close()

	decoder := xml.NewDecoder(rc)
	var rows [][]string
	var currentRow []string
	var currentVal strings.Builder
	var cellType string
	var cellCol, cellStyle int
	var inValue, inInline bool
	phonetic := 0 // inside a reading hint (<rPh>) of an inline string
	nextCol := 0
	// Cells may point at one large shared string again and again; count the
	// text they stand for so a small sheet cannot render gigabytes.
	var cellBytes int64
	maxBytes := ob.remaining()

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		switch elem := tok.(type) {
		case xml.StartElement:
			switch elem.Name.Local {
			case "row":
				currentRow = nil
				nextCol = 0
				for _, attr := range elem.Attr {
					if attr.Name.Local == "r" {
						if n, err := strconv.Atoi(attr.Value); err == nil && n > maxXLSXRows {
							return "", fmt.Errorf("%w: worksheet row %d is past the last row Excel allows (%d)", ErrCorruptInput, n, maxXLSXRows)
						}
					}
				}
			case "c":
				currentVal.Reset()
				cellType = ""
				cellCol = -1
				cellStyle = 0
				for _, attr := range elem.Attr {
					switch attr.Name.Local {
					case "t":
						cellType = attr.Value
					case "r":
						cellCol = colIndex(attr.Value)
					case "s":
						cellStyle, _ = strconv.Atoi(attr.Value)
					}
				}
				if cellCol < 0 {
					cellCol = nextCol
				}
				if cellCol >= maxXLSXCols {
					return "", fmt.Errorf("%w: worksheet column %d is past XFD (%d columns)", ErrCorruptInput, cellCol+1, maxXLSXCols)
				}
			case "v":
				inValue = true
			case "is":
				inInline = true
			case "rPh":
				phonetic++
			}
		case xml.EndElement:
			switch elem.Name.Local {
			case "row":
				if hasContent(currentRow) {
					rows = append(rows, currentRow)
				}
			case "c":
				val := strings.TrimSpace(currentVal.String())
				if cellType == "inlineStr" || cellType == "str" {
					val = strings.TrimSpace(unescapeST(val))
				}
				switch cellType {
				case "s":
					if val != "" {
						idx, err := strconv.Atoi(val)
						if err != nil || idx < 0 || idx >= len(sharedStrings) {
							return "", fmt.Errorf("%w: a cell uses shared string %q of %d", ErrCorruptInput, val, len(sharedStrings))
						}
						val = sharedStrings[idx]
					}
				case "", "n":
					// Dates and per cents are numbers with such a format; anything else stays as stored.
					if formats.isDate(cellStyle) || formats.isPercent(cellStyle) {
						if v, err := strconv.ParseFloat(val, 64); err == nil {
							val = formats.number(cellStyle, v)
						}
					}
				case "b":
					if val == "1" {
						val = "TRUE"
					} else if val == "0" {
						val = "FALSE"
					}
				}
				// Padding cells of a sparse row cost memory (a string header
				// each) and render as a separator: charge them too.
				cellBytes += int64(max(0, cellCol-len(currentRow))) * xlsxPadCost
				if cellBytes += int64(len(val)) + xlsxPadCost; cellBytes > maxBytes {
					return "", fmt.Errorf("%w: worksheet text exceeds %d bytes (GLEANN_DOCS_MAX_MARKDOWN_BYTES)", ErrTooLarge, maxBytes)
				}
				// Sparse files omit empty cells: place by column, not by order.
				for len(currentRow) < cellCol {
					currentRow = append(currentRow, "")
				}
				currentRow = append(currentRow, val)
				nextCol = cellCol + 1
			case "v":
				inValue = false
			case "is":
				inInline = false
			case "rPh":
				phonetic--
			}
		case xml.CharData:
			if (inValue || inInline) && phonetic == 0 {
				currentVal.Write(elem)
			}
		}
	}

	if len(rows) == 0 {
		return "", nil
	}

	return rowsToMarkdown(ob, rows)
}

// rowsToMarkdown renders sparse rows as a markdown table whose first row is the
// header, through the shared table writer. The table is built in a fragment
// that draws on the conversion's budget and is refunded when the text is
// handed to the caller, who charges it where it keeps it.
func rowsToMarkdown(ob *outBudget, rows [][]string) (string, error) {
	esc := func(s string) string {
		s = strings.ReplaceAll(s, "|", "\\|")
		s = strings.ReplaceAll(s, "\r\n", "<br>")
		s = strings.ReplaceAll(s, "\n", "<br>")
		return s
	}
	out := newMDBuilderOn(ob)
	if err := writeTable(out, rows, remainingBudget(out), tableOpts{trimTrailing: true, escape: esc, trailingNewline: true}); err != nil {
		return "", err
	}
	if err := out.Err(); err != nil {
		return "", err
	}
	res := out.String()
	out.Discard()
	return res, nil
}

var stEscape = regexp.MustCompile(`_x[0-9A-Fa-f]{4}_`)

// unescapeST undoes the _xHHHH_ form in which Office strings hold characters
// XML does not allow, "_x000D_" for a carriage return and "_x005F_" for an
// underscore that would start such a form. Control characters are dropped.
func unescapeST(s string) string {
	if !strings.Contains(s, "_x") {
		return s
	}
	return stEscape.ReplaceAllStringFunc(s, func(m string) string {
		n, _ := strconv.ParseUint(m[2:6], 16, 16)
		switch {
		case n == '\t' || n == '\n':
			return string(rune(n))
		case n < 0x20 || n >= 0xD800 && n < 0xE000:
			return ""
		}
		return string(rune(n))
	})
}

func hasContent(row []string) bool {
	for _, c := range row {
		if c != "" {
			return true
		}
	}
	return false
}
