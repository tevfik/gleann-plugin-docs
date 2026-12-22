//go:build !anydoc

package engine

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// AnyDocEmbedded reports that this binary was built without anydoc.
const AnyDocEmbedded = false

// anyDocCommand returns the anydoc CLI call for path: the program is looked up
// on PATH, then in the standard cargo and local locations. nil: not installed.
func anyDocCommand(lookPath func(string) (string, error), path string) []string {
	if p, err := lookPath("anydoc"); err == nil {
		return []string{p, path}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, p := range []string{
			filepath.Join(home, ".cargo", "bin", "anydoc"),
			filepath.Join(home, ".local", "bin", "anydoc"),
		} {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return []string{p, path}
			}
		}
	}
	return nil
}

// RunAnyDocChild exists only in builds with the anydoc tag.
func RunAnyDocChild(string, io.Writer) error {
	return errors.New("built without anydoc")
}
