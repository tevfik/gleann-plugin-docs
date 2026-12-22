package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"
)

// AnyDocChildCommand is the hidden subcommand that converts one file with the
// embedded anydoc and prints the Markdown (see RunAnyDocChild).
const AnyDocChildCommand = "anydoc-convert"

// anyDocTimeout ends a conversion that hangs. Real files take milliseconds.
const anyDocTimeout = 2 * time.Minute

var errAnyDocNotAvailable = errors.New("anydoc not available")

// anyDocAvailable reports whether anydoc is embedded or its CLI is installed.
func anyDocAvailable(lookPath func(string) (string, error)) bool {
	return anyDocCommand(lookPath, "") != nil
}

// convertAnyDoc converts a file with the embedded anydoc or its CLI, both in a
// child process.
func convertAnyDoc(ctx context.Context, filePath string) (string, error) {
	args := anyDocCommand(exec.LookPath, filePath)
	if args == nil {
		return "", errAnyDocNotAvailable
	}
	ctx, cancel := context.WithTimeout(ctx, anyDocTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	killTree(cmd)
	cmd.WaitDelay = childWaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("%w: anydoc: %w", ErrBackendUnavailable, err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%w: anydoc failed to start: %w", ErrBackendUnavailable, err)
	}
	// Bound the output at the Markdown cap so a runaway converter cannot fill memory.
	limit := MaxMarkdownBytes()
	out, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(out)) > limit {
		cancel()
		_ = cmd.Wait()
		return "", fmt.Errorf("%w: anydoc output exceeds %d bytes", ErrTooLarge, limit)
	}
	if err := cmd.Wait(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", fmt.Errorf("anydoc: %w: %w", cerr, err)
		}
		if childCrashed(err) { // the file did it, and would do it again
			return "", fmt.Errorf("%w: anydoc crashed: %w", ErrCorruptInput, err)
		}
		return "", fmt.Errorf("anydoc failed: %w", err)
	}
	if readErr != nil {
		return "", fmt.Errorf("anydoc: %w", readErr)
	}
	return string(out), nil
}

// convertInstalledAnyDoc is used for the formats with a native reader: an
// anydoc CLI the user installed goes first, the embedded one does not (the
// native readers also handle text boxes, dates and embedded pictures).
func convertInstalledAnyDoc(ctx context.Context, filePath string) (string, error) {
	if AnyDocEmbedded {
		return "", errAnyDocNotAvailable
	}
	return convertAnyDoc(ctx, filePath)
}
