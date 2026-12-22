// Package datadir locates gleann's data directory, which the plugin shares.
package datadir

import (
	"os"
	"path/filepath"
	"strings"
)

// Env names the directory gleann itself uses instead of ~/.gleann.
const Env = "GLEANN_CONFIG_DIR"

// Dir returns the data directory: $GLEANN_CONFIG_DIR (a leading ~ is
// expanded, as gleann does), else ~/.gleann.
func Dir() string {
	d := os.Getenv(Env)
	if d == "" {
		return home(".gleann")
	}
	if d == "~" {
		return home()
	}
	if strings.HasPrefix(d, "~/") || strings.HasPrefix(d, `~\`) {
		return home(d[2:])
	}
	return d
}

// Path returns the location of a file or directory in Dir. One that exists
// only in ~/.gleann, where versions that ignored GLEANN_CONFIG_DIR put it, is
// used from there.
func Path(elem ...string) string {
	p := filepath.Join(append([]string{Dir()}, elem...)...)
	if _, err := os.Stat(p); err != nil {
		old := home(append([]string{".gleann"}, elem...)...)
		if _, err := os.Stat(old); err == nil {
			return old
		}
	}
	return p
}

func home(elem ...string) string {
	h, _ := os.UserHomeDir() // "" gives a relative path
	return filepath.Join(append([]string{h}, elem...)...)
}
