package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Damaged OLE2 allocation tables: every case used to end the whole process
// (log.Fatal in the former library) or to read in circles until memory ran out.
func TestDamagedXLSContainerIsCorruptInput(t *testing.T) {
	raw, err := os.ReadFile(xlsDir + "rich.xls")
	if err != nil {
		t.Fatal(err)
	}
	u32 := func(b []byte, off int) uint32 { return binary.LittleEndian.Uint32(b[off:]) }
	fat := 512 + int(u32(raw, 76))*512
	dir := 512 + int(u32(raw, 48))*512
	book := int(u32(raw, dir+oleDirEntry+116)) // the second directory entry is the Workbook stream
	put := func(off int, v uint32) func([]byte) {
		return func(b []byte) { binary.LittleEndian.PutUint32(b[off:], v) }
	}
	for name, damage := range map[string]func([]byte){
		"chain leaves the file":    put(fat+4*book, 0x00FFFFFF),
		"chain is a loop":          put(fat+4*(book+1), uint32(book)),
		"chain ends early":         put(fat+4*book, oleEndOfChain),
		"directory starts outside": put(48, 0x00FFFFFF),
		"DIFAT chain is a loop": func(b []byte) {
			put(68, 0)(b)
			put(512+508, 0)(b)
		},
		"FAT sector outside":   put(76, 0x00FFFFFF),
		"stream over the file": put(dir+oleDirEntry+120, 0x7FFFFFFF),
	} {
		t.Run(name, func(t *testing.T) {
			b := append([]byte(nil), raw...)
			damage(b)
			p := filepath.Join(t.TempDir(), "x.xls")
			if err := os.WriteFile(p, b, 0o600); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := (&EIFDoclingEngine{}).Convert(context.Background(), p)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, ErrCorruptInput) {
					t.Errorf("err = %v, want ErrCorruptInput", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("still reading after 20 s")
			}
		})
	}
}

// The deadline must end a conversion whose wrapper script leaves a child behind
// that holds the output pipe, and end that child too.
func TestLibreOfficeDeadlineKillsItsChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	dir := fakeTool(t, "soffice", "sleep 30 &\necho $! > '"+pidFile+"'\nwait")
	t.Setenv("GLEANN_SOFFICE", filepath.Join(dir, "soffice"))
	doc := filepath.Join(t.TempDir(), "a.doc")
	if err := os.WriteFile(doc, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, _, err := (&EIFDoclingEngine{}).Convert(ctx, doc)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("returned after %v", d)
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	// ps fails for a process that is gone; a zombie waiting for its reaper is dead too.
	for i := 0; ; i++ {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strings.TrimSpace(string(pid))).Output()
		if err != nil || strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			return
		}
		if i == 50 {
			t.Fatalf("the child is still running (%s)", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// boxPDF is a one-page PDF with the given page boxes and no content.
func boxPDF(t *testing.T, boxes string) string {
	t.Helper()
	for _, tool := range []string{"pdfinfo", "pdftoppm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s (poppler-utils) is not installed", tool)
		}
	}
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	var offs []int
	for i, o := range []string{"<</Type/Catalog/Pages 2 0 R>>", "<</Type/Pages/Kids[3 0 R]/Count 1>>",
		"<</Type/Page/Parent 2 0 R/Resources<<>>" + boxes + ">>"} {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj%sendobj\n", i+1, o)
	}
	xref := b.Len()
	b.WriteString("xref\n0 4\n0000000000 65535 f \n")
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer<</Size 4/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", xref)
	p := filepath.Join(t.TempDir(), "box.pdf")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A tiny PDF with a huge page is refused before pdftoppm writes a gigabyte, also
// when a small crop box hides the size.
func TestHugePageIsRefusedBeforeRendering(t *testing.T) {
	for name, boxes := range map[string]string{
		"media box": "/MediaBox[0 0 7200 14400]",
		"crop box":  "/MediaBox[0 0 7200 14400]/CropBox[0 0 100 100]",
	} {
		t.Run(name, func(t *testing.T) {
			pdf := boxPDF(t, boxes)
			ran := filepath.Join(t.TempDir(), "ran")
			fakePdftoppm(t, "touch '"+ran+"'; exit 1")
			_, cleanup, err := renderPDFPagesDPI(t.Context(), pdf, 1, 1, 150)
			cleanup()
			if !errors.Is(err, ErrImageTooLarge) {
				t.Errorf("err = %v, want ErrImageTooLarge", err)
			}
			if _, err := os.Stat(ran); err == nil {
				t.Error("pdftoppm ran")
			}
		})
	}
	pdf := boxPDF(t, "/MediaBox[0 0 612 792]")
	imgs, cleanup, err := renderPDFPagesDPI(t.Context(), pdf, 1, 1, 150)
	defer cleanup()
	if err != nil || len(imgs) != 1 {
		t.Errorf("a letter page: %v, %v", imgs, err)
	}
}

// Pages of a document that is rendered as a whole are rendered in batches.
func TestWholeDocumentIsRenderedInBatches(t *testing.T) {
	pdf := buildTestPDF(t, make([]testPDFPage, 2*renderPages+1)...)
	real, err := exec.LookPath("pdftoppm")
	if err != nil {
		t.Skip(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	fakePdftoppm(t, `echo run >> '`+calls+`'; exec '`+real+`' "$@"`)
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "1")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	n := 0
	eng := &EIFDoclingEngine{hybrid: &pageOCR{read: func(int) (string, error) { n++; return fmt.Sprintf("page %d.", n), nil }}}
	md, pages, err := eng.Convert(t.Context(), pdf)
	if err != nil || pages != 2*renderPages+1 || !strings.HasPrefix(md, "page 1.") || !strings.HasSuffix(md, fmt.Sprintf("page %d.", pages)) {
		t.Fatalf("pages = %d, err = %v, md = %q", pages, err, md)
	}
	if b, _ := os.ReadFile(calls); strings.Count(string(b), "run") != 3 {
		t.Errorf("pdftoppm ran %d times, want 3", strings.Count(string(b), "run"))
	}
}

// A text layer over the cap is refused while it is read, not after.
func TestPDFTextLayerIsBounded(t *testing.T) {
	t.Setenv("GLEANN_DOCS_MAX_MARKDOWN_BYTES", "1000")
	dir := fakeTool(t, "pdftotext", "yes lorem ipsum") // never ends
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pdf := filepath.Join(t.TempDir(), "a.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, _, err := (&EIFDoclingEngine{}).Convert(ctx, pdf); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// The model search never leaves the installation and the user's home.
func TestModelSearchUsesNoSharedOrRelativePath(t *testing.T) {
	const model = "granite_docling_bitnet_dense.eifm"
	cwd := t.TempDir()
	for _, d := range []string{"artifacts/granite_docling", ".gleann/models"} {
		if err := os.MkdirAll(filepath.Join(cwd, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cwd, d, model), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(cwd)
	t.Setenv("GLEANN_DOCLING_MODEL", "")
	for _, home := range []string{t.TempDir(), ""} {
		t.Setenv("HOME", home)
		if got, _ := resolveModelPaths("", ""); got != "" {
			t.Errorf("HOME=%q: model %q", home, got)
		}
	}
	src, err := os.ReadFile(filepath.Join(sourceDir(t), "docling_eif.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), `"/tmp/`) {
		t.Error("docling_eif.go names a path in /tmp")
	}
}

func sourceDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("no source path")
	}
	return filepath.Dir(file)
}
