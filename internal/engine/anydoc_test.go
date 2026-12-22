package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const rtfSample = `{\rtf1\ansi Merhaba {\b gleann}, toplant\u305? notu.\par Ikinci paragraf.\par}`

func writeRTF(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "not.rtf")
	if err := os.WriteFile(p, []byte(rtfSample), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEmbeddedAnyDocReadsRTF(t *testing.T) {
	if !AnyDocEmbedded {
		t.Skip("built without the anydoc tag")
	}
	t.Setenv("PATH", t.TempDir()) // neither an anydoc CLI nor LibreOffice
	eng := &EIFDoclingEngine{}
	md, _, err := eng.Convert(context.Background(), writeRTF(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md, "toplantı") || !strings.Contains(md, "Ikinci paragraf") {
		t.Errorf("markdown = %q", md)
	}
	if m := eng.MissingFormats(); slices.Contains(m, ".rtf") || slices.Contains(m, ".doc") {
		t.Errorf("missing = %v", m)
	}
}

// A converter that dies must fail the one conversion with 422, not the server.
func TestEmbeddedAnyDocCrashIsCorruptInput(t *testing.T) {
	if !AnyDocEmbedded {
		t.Skip("built without the anydoc tag")
	}
	t.Setenv("FAKE_ANYDOC_CRASH", "1")
	_, _, err := (&EIFDoclingEngine{}).Convert(context.Background(), writeRTF(t))
	if !errors.Is(err, ErrCorruptInput) {
		t.Fatalf("got %v, want ErrCorruptInput", err)
	}
}

// The native reader keeps .docx when anydoc is embedded.
func TestDocxKeepsTheNativeReader(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	md, _, err := (&EIFDoclingEngine{}).Convert(context.Background(), "../../testdata/documents/technical_report.docx")
	if err != nil || !strings.HasPrefix(md, "# Vector Database Performance Report") {
		t.Fatalf("err %v, markdown %.80q", err, md)
	}
}

// Without anydoc, LibreOffice converts the OpenDocument formats and .rtf.
func TestLibreOfficeReadsRTFWithoutAnyDoc(t *testing.T) {
	if AnyDocEmbedded {
		t.Skip("anydoc goes first in this build")
	}
	docx, err := filepath.Abs("../../testdata/documents/technical_report.docx")
	if err != nil {
		t.Fatal(err)
	}
	// A soffice that "converts" by copying a .docx to --outdir (the 7th argument).
	bin := filepath.Join(t.TempDir(), "soffice")
	script := "#!/bin/sh\n[ \"$5\" = docx ] || exit 1\n/bin/cp '" + docx + "' \"$7/not.docx\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GLEANN_SOFFICE", bin)
	eng := &EIFDoclingEngine{}
	md, _, err := eng.Convert(context.Background(), writeRTF(t))
	if err != nil || !strings.Contains(md, "Vector Database Performance Report") {
		t.Fatalf("err %v, markdown %.80q", err, md)
	}
	if m := eng.MissingFormats(); slices.Contains(m, ".odt") {
		t.Errorf("missing = %v", m)
	}

	t.Setenv("GLEANN_SOFFICE", "")
	if _, _, err := eng.Convert(context.Background(), writeRTF(t)); !errors.Is(err, ErrBackendUnavailable) {
		t.Errorf("with neither: %v, want ErrBackendUnavailable", err)
	}
}
