package engine

import (
	"context"
	"strings"
	"testing"
)

func TestAnyDocSupported(t *testing.T) {
	for _, ext := range []string{".odt", ".ods", ".odp", ".rtf", ".docx", ".pptx", ".xlsx", ".epub"} {
		if !IsAnyDocSupported(ext) {
			t.Errorf("expected IsAnyDocSupported(%s) = true", ext)
		}
	}
}

func TestAnyDocConvert(t *testing.T) {
	if !HasInProcessAnyDoc {
		t.Skip("built without the anydoc tag")
	}
	md, err := convertAnyDoc(context.Background(), "../../testdata/documents/technical_report.docx")
	if err != nil {
		t.Fatalf("convertAnyDoc failed: %v", err)
	}
	if !strings.Contains(md, "Vector Database Performance Report") {
		t.Errorf("expected markdown to contain report title, got: %.100s", md)
	}
}
