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
		{"stage refuses the payload size", &oip.StatusError{Code: 413}, ErrPageUnreadable},
		{"stage refuses the media type", &oip.StatusError{Code: 415}, ErrPageUnreadable},
		{"stage times the request out", &oip.StatusError{Code: 408}, ErrBackendUnavailable},
		{"stage does not know the method", &oip.StatusError{Code: 405}, ErrInternal},
		{"stage reports a conflict", &oip.StatusError{Code: 409}, ErrInternal},
		{"malformed answer: a fault of the server", fmt.Errorf("det: %w: output is missing", oip.ErrBadResponse), ErrBackendUnavailable},
		{"answer too large: a fault of the server", fmt.Errorf("det: %w", oip.ErrResponseTooLarge), ErrBackendUnavailable},
		{"over the order limit, no local order model", fmt.Errorf("%w: 900 lines are over what the server orders: %w", indra.ErrOrderLimit, errors.New("ort: cannot open the order model")), ErrBackendUnavailable},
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
		for _, other := range []error{ErrPageUnreadable, ErrInternal, ErrBackendUnavailable} {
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
	if err := renderError(t.Context(), fmt.Errorf("run: %w", exec.ErrNotFound), ""); !errors.Is(err, ErrBackendUnavailable) {
		t.Errorf("a missing pdftoppm: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := renderError(ctx, errors.New("signal: killed"), ""); !errors.Is(err, context.Canceled) {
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

// A full disk is the service's, however pdftoppm says so: a write failure exits 1 like a PDF that cannot be
// opened, or exits 0 with an empty page image. The poppler exit codes are not relied on.
func TestRenderWriteFailureIsInternal(t *testing.T) {
	cases := []struct {
		name, body string
		want, not  error
	}{
		{"could not write, exit 1", `echo "I/O Error: Could not write image to /tmp/x/page-1.png; exiting" >&2; exit 1`, ErrInternal, ErrCorruptInput},
		{"7 KB of warnings, then the write error", `i=0; while [ $i -lt 120 ]; do echo "Syntax Error (1234): Illegal character in content stream, skipping it" >&2; i=$((i+1)); done; echo "I/O Error: Could not write image to /tmp/x/page-1.png; exiting" >&2; exit 1`, ErrInternal, ErrCorruptInput},
		{"the child runs in the C locale", `[ "$LC_ALL" = C ] && [ "$LANG" = C ] && echo "I/O Error: Could not write image" >&2; exit 1`, ErrInternal, ErrCorruptInput},
		{"no space, exit 1", `echo "Error: No space left on device" >&2; exit 1`, ErrInternal, ErrCorruptInput},
		{"exit 2: the output cannot be opened", `exit 2`, ErrInternal, ErrCorruptInput},
		{"exit 99: other", `exit 99`, ErrInternal, ErrCorruptInput},
		{"empty image, exit 0", `for last; do :; done; : > "${last}-1.tif"`, ErrInternal, ErrCorruptInput},
		{"cut image, exit 0", `for last; do :; done; printf '\211PNG\r\n' > "${last}-1.tif"`, ErrInternal, ErrCorruptInput},
		{"the PDF cannot be opened, exit 1", `echo "Syntax Error: Couldn't read xref table" >&2; exit 1`, ErrCorruptInput, ErrInternal},
		{"permissions, exit 3", `echo "Error: Incorrect password" >&2; exit 3`, ErrCorruptInput, ErrInternal},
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
}

// A rendered image over the pixel budget stays 413 (ErrTooLarge), not a failure of the service.
func TestRenderedImageTooLargeStaysTooLarge(t *testing.T) {
	pdf := layeredPDF(t, digitalText, "")
	t.Setenv("GLEANN_DOCS_MAX_PIXELS", "10")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	_, _, err := (&EIFDoclingEngine{hybrid: &pageOCR{read: func(int) (string, error) { return "x", nil }}}).Convert(t.Context(), pdf)
	if !errors.Is(err, ErrTooLarge) || errors.Is(err, ErrInternal) {
		t.Fatalf("err = %v", err)
	}
}

// A picture the client sent that does not decode is still the client's: 422.
func TestUserPictureThatDoesNotDecodeIsCorruptInput(t *testing.T) {
	notAPicture := filepath.Join(t.TempDir(), "x.png")
	if err := os.WriteFile(notAPicture, []byte("this is not a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&EIFDoclingEngine{}).Convert(t.Context(), notAPicture); !errors.Is(err, ErrCorruptInput) || errors.Is(err, ErrInternal) {
		t.Errorf("err = %v", err)
	}
}

// "neither OCR nor the VLM is available" is a missing backend (503) on every route.
func TestAllVLMRouteWithoutReaderIsUnavailable(t *testing.T) {
	pdf := layeredPDF(t, "", "")
	t.Setenv("GLEANN_DOCLING_FORCE_VLM", "1")
	t.Setenv("GLEANN_DOCLING_VLM", "0")
	_, _, err := (&EIFDoclingEngine{}).Convert(t.Context(), pdf)
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

// A converter killed by a signal (out of memory, a crash) is a failure of the service, not damaged input; one that
// exits with a code stays input it could not read.
func TestClassifyErrorChildKilledBySignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell")
	}
	killed := exec.Command("sh", "-c", "kill -9 $$").Run()
	exited := exec.Command("sh", "-c", "exit 3").Run()
	if got := classifyError(killed); !errors.Is(got, ErrInternal) || errors.Is(got, ErrCorruptInput) {
		t.Errorf("killed: %v", got)
	}
	if got := classifyError(exited); !errors.Is(got, ErrCorruptInput) {
		t.Errorf("exit 3: %v", got)
	}
}
