package engine

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// Whose fault a failed read is decides the class of the error: the document (422), an unavailable service (503) or
// this service itself (500).
func TestPageFailureByCause(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error // the class the error must be in
	}{
		{"stage says the input is bad", &oip.StatusError{Code: 400, Msg: "bad tensor"}, ErrPageUnreadable},
		{"stage refuses the shape", &oip.StatusError{Code: 422}, ErrPageUnreadable},
		{"malformed answer", fmt.Errorf("det: %w: output is missing", oip.ErrBadResponse), ErrPageUnreadable},
		{"answer too large", fmt.Errorf("det: %w", oip.ErrResponseTooLarge), ErrPageUnreadable},
		{"over the order limit", fmt.Errorf("%w: 900 lines are over what the server orders: %w", indra.ErrOrderLimit, errors.New("no local model")), ErrPageUnreadable},
		{"picture does not decode", fmt.Errorf("decoding: %w", image.ErrFormat), ErrPageUnreadable},
		{"truncated picture", io.ErrUnexpectedEOF, ErrPageUnreadable},
		{"the stage has a model error", &oip.StatusError{Code: 500, Msg: "model crashed"}, ErrBackendUnavailable},
		{"VLM that cannot load", fmt.Errorf("%w: failed to lazy-load VLM: bad model", ErrInternal), ErrInternal},
		{"local model run error in an all-local setup", errors.New("layout inference: ort: shape mismatch"), ErrInternal},
		{"full disk", &os.PathError{Op: "write", Path: "/tmp/x", Err: errors.New("no space left on device")}, ErrInternal},
		{"outage stays an outage", fmt.Errorf("%w: down", oip.ErrInferUnavailable), oip.ErrInferUnavailable},
		{"typed corrupt input stays", fmt.Errorf("x: %w", ErrCorruptInput), ErrCorruptInput},
	}
	for _, c := range cases {
		got := pageFailure(c.err, "OCR failed on page 1 of a.pdf")
		if !errors.Is(got, c.want) {
			t.Errorf("%s: %v is not %v", c.name, got, c.want)
		}
		// Never in a class of a different fault.
		for _, other := range []error{ErrPageUnreadable, ErrInternal} {
			if other != c.want && errors.Is(got, other) {
				t.Errorf("%s: %v is also %v", c.name, got, other)
			}
		}
	}
	// The class survives classifyError, which the Convert wrapper applies last.
	for _, c := range cases {
		if got := classifyError(pageFailure(c.err, "p")); !errors.Is(got, c.want) {
			t.Errorf("%s: classifyError gave %v", c.name, got)
		}
	}
}

// A VLM that cannot load is a failure of this service: 500, not "this page cannot be read".
func TestVLMThatCannotLoadIsInternal(t *testing.T) {
	notAModel := filepath.Join(t.TempDir(), "model.eifm")
	if err := os.WriteFile(notAModel, []byte("not a model"), 0o600); err != nil {
		t.Fatal(err)
	}
	pdf := layeredPDF(t, digitalText, "", "")
	t.Setenv("GLEANN_DOCLING_VLM", "1")
	_, _, err := (&EIFDoclingEngine{modelPath: notAModel}).Convert(t.Context(), pdf)
	if !errors.Is(err, ErrInternal) || errors.Is(err, ErrPageUnreadable) {
		t.Fatalf("err = %v; want ErrInternal and not ErrPageUnreadable", err)
	}
}

// fakePdftoppm puts a pdftoppm on PATH that runs the shell body.
func fakePdftoppm(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake poppler tool is a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pdftoppm"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// pdftoppm that exits 1 (the PDF cannot be rendered) is the document's fault; one that is killed is the service's.
func TestRenderFailureByCause(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
		not  error
	}{
		{"exit 1: the PDF is damaged", "exit 1", ErrCorruptInput, ErrInternal},
		{"killed by a signal: a crash", "kill -9 $$", ErrInternal, ErrCorruptInput},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pdf := layeredPDF(t, digitalText, "")
			fakePdftoppm(t, c.body)
			t.Setenv("GLEANN_DOCLING_VLM", "0")
			_, _, err := (&EIFDoclingEngine{hybrid: &pageOCR{read: func(int) (string, error) { return "x", nil }}}).Convert(t.Context(), pdf)
			if !errors.Is(err, c.want) || errors.Is(err, c.not) || errors.Is(err, ErrPageUnreadable) {
				t.Fatalf("err = %v; want %v only", err, c.want)
			}
		})
	}
	if err := renderError(t.Context(), fmt.Errorf("run: %w", exec.ErrNotFound)); !errors.Is(err, ErrBackendUnavailable) {
		t.Errorf("a missing pdftoppm: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := renderError(ctx, errors.New("signal: killed")); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled render: %v", err)
	}
}

// A temp directory that cannot be created (a full or read-only disk) is a failure of the service.
func TestRenderWithoutTempSpaceIsInternal(t *testing.T) {
	pdf := layeredPDF(t, digitalText, "")
	old, _ := tempRoot.Load().(string)
	t.Cleanup(func() { SetTempDir(old) })
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	SetTempDir(filepath.Join(blocker, "sub")) // a directory below a regular file cannot exist
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	_, _, err := (&EIFDoclingEngine{hybrid: &pageOCR{read: func(int) (string, error) { return "x", nil }}}).Convert(t.Context(), pdf)
	if !errors.Is(err, ErrInternal) || errors.Is(err, ErrPageUnreadable) {
		t.Fatalf("err = %v; want ErrInternal", err)
	}
}

// m-b: a standalone picture whose stage answers 400 is a 422 like a scanned page, not a 500.
func TestStandaloneImageStageAnswersByCause(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"400: the input is bad", &oip.StatusError{Code: 400, Msg: "bad input"}, ErrPageUnreadable},
		{"500: the server failed", &oip.StatusError{Code: 500}, ErrBackendUnavailable},
		{"a local failure", errors.New("ort: run failed"), ErrInternal},
		{"an outage", fmt.Errorf("%w: down", oip.ErrInferUnavailable), ErrBackendUnavailable},
	}
	for _, ext := range []string{".png", ".jpg"} {
		for _, c := range cases {
			t.Run(ext+" "+c.name, func(t *testing.T) {
				img := filepath.Join(t.TempDir(), "scan"+ext)
				data, err := os.ReadFile(fixtureAbs(t))
				if err != nil {
					t.Fatal(err)
				}
				if ext == ".jpg" {
					data = jpegOf(t, data)
				}
				if err := os.WriteFile(img, data, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("GLEANN_DOCLING_VLM", "0")
				reads := &pageOCR{read: func(int) (string, error) { return "", c.err }}
				md, _, err := (&EIFDoclingEngine{hybrid: reads}).Convert(t.Context(), img)
				if md != "" || !errors.Is(err, c.want) {
					t.Fatalf("md = %q, err = %v; want %v", md, err, c.want)
				}
				if c.want != ErrPageUnreadable && errors.Is(err, ErrPageUnreadable) {
					t.Errorf("a failure of the service is not the document's: %v", err)
				}
			})
		}
	}
}

func jpegOf(t *testing.T, pngData []byte) []byte {
	t.Helper()
	img, _, err := image.Decode(strings.NewReader(string(pngData)))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return []byte(b.String())
}
