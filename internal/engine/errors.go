package engine

import (
	"archive/zip"
	"compress/flate"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"os/exec"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/tesseract"
)

// Typed conversion failures. The HTTP layer maps them to status codes:
// ErrCorruptInput and ErrPageUnreadable to 422 (this document cannot be read),
// ErrBackendUnavailable to 503, ErrInternal to 500 (a failure of this service,
// not of the document), ErrTooLarge to 413.
var (
	// ErrCorruptInput marks a file that is damaged or is not what its
	// extension says.
	ErrCorruptInput = errors.New("corrupt or unreadable input")
	// ErrBackendUnavailable marks a format that needs a tool or model this
	// installation does not have.
	ErrBackendUnavailable = errors.New("backend unavailable")
	// ErrPageUnreadable marks a scanned page or picture that needed OCR and
	// could not be read (a malformed answer from the inference server, a page
	// over what a stage takes, a failed render). The conversion fails: a
	// document without that page would be indexed as if it had none.
	ErrPageUnreadable = errors.New("a page could not be read")
	// ErrInternal marks a failure of this service while it read a page: a VLM
	// that cannot load, a full disk, a crashed child process, a local model
	// that fails to run. The document is not at fault.
	ErrInternal = errors.New("internal error")
	// ErrTooLarge marks an input that exceeds a size, pixel or entry limit.
	ErrTooLarge = errors.New("input exceeds a size limit")
	// ErrImageTooLarge is an ErrTooLarge for an image over the pixel budget.
	ErrImageTooLarge = fmt.Errorf("%w: image exceeds the pixel budget", ErrTooLarge)
)

// classifyError tags err with one of the typed errors when its cause is
// recognised. The original error stays in the chain. Context errors and
// already typed errors are returned unchanged.
func classifyError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, ErrCorruptInput), errors.Is(err, ErrBackendUnavailable), errors.Is(err, ErrTooLarge),
		errors.Is(err, ErrPageUnreadable), errors.Is(err, ErrInternal):
		return err
	case errors.Is(err, tesseract.ErrOutputTooLarge):
		return fmt.Errorf("%w: %w", ErrTooLarge, err)
	case errors.Is(err, errAnyDocNotAvailable), errors.Is(err, exec.ErrNotFound), errors.Is(err, tesseract.ErrUnusable),
		errors.Is(err, oip.ErrInferUnavailable):
		return fmt.Errorf("%w: %w", ErrBackendUnavailable, err)
	}
	var exitErr *exec.ExitError
	var xmlErr *xml.SyntaxError
	var flateErr flate.CorruptInputError
	if errors.As(err, &exitErr) && exitErr.ExitCode() < 0 {
		// A child killed by a signal (out of memory, a crash) is not damaged input.
		return fmt.Errorf("%w: %w", ErrInternal, err)
	}
	switch {
	case errors.Is(err, zip.ErrFormat), errors.Is(err, zip.ErrChecksum), errors.Is(err, zip.ErrAlgorithm),
		errors.Is(err, image.ErrFormat), errors.Is(err, io.ErrUnexpectedEOF),
		errors.As(err, &xmlErr), errors.As(err, &flateErr), errors.As(err, &exitErr):
		return fmt.Errorf("%w: %w", ErrCorruptInput, err)
	}
	return err
}
