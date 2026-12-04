//go:build embedmodels

package docparser

import (
	"embed"
	"io/fs"
)

// Models are copied here by `make download-doc-models` (the directory is
// git-ignored) and linked into the binary with `-tags embedmodels`.
//
//go:embed all:embedded
var embeddedFS embed.FS

func embeddedModel(name string) ([]byte, bool) {
	b, err := embeddedFS.ReadFile("embedded/" + name)
	return b, err == nil
}

// embeddedHas reports whether the model is embedded without copying it out (a presence check runs on every /health).
func embeddedHas(name string) bool {
	_, err := fs.Stat(embeddedFS, "embedded/"+name)
	return err == nil
}
