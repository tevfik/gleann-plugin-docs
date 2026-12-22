package engine

import (
	"os/exec"

	"github.com/tevfik/gleann-plugin-docs/internal/systools"
)

// SystemTools reports the external programs conversions need on this machine.
// LibreOffice is listed only when nothing else reads its formats.
func SystemTools() []systools.Tool {
	tools := systools.Check([]systools.Spec{{
		Name:      "poppler",
		Programs:  []string{"pdftotext", "pdftoppm"},
		NeededFor: "PDF files",
		Packages: map[string]string{"apt-get": "poppler-utils", "dnf": "poppler-utils", "pacman": "poppler",
			"zypper": "poppler-tools", "apk": "poppler-utils", "brew": "poppler"},
	}})
	if anyDocAvailable(exec.LookPath) {
		return tools
	}
	office := systools.Check([]systools.Spec{{
		Name:      "libreoffice",
		Programs:  []string{"soffice"},
		NeededFor: ".doc, .ppt, .odt, .ods, .odp and .rtf files",
		Packages: map[string]string{"apt-get": "libreoffice", "dnf": "libreoffice", "pacman": "libreoffice-fresh",
			"zypper": "libreoffice", "apk": "libreoffice"},
	}})[0]
	if _, err := findSoffice(); err == nil { // also GLEANN_SOFFICE and `libreoffice`
		office.OK, office.Install = true, nil
	}
	return append(tools, office)
}
