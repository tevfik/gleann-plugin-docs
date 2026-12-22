// Package systools reports the external programs the plugin needs and how to
// install them here. `deps` prints the report; gleann reads its --json form
// after installing the plugin and in `gleann doctor`.
package systools

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Tool is one external program (or a small set from one package).
type Tool struct {
	Name      string   `json:"name"`
	OK        bool     `json:"ok"`
	NeededFor string   `json:"needed_for"`
	Install   []string `json:"install,omitempty"` // command that installs it; empty: no known package manager
}

// Spec names a tool, the programs that must exist and its package per manager.
type Spec struct {
	Name      string
	Programs  []string
	NeededFor string
	Packages  map[string]string // package manager -> package
}

// managers are tried in order. brew comes last: on Linux it is an addition to
// the package manager of the system.
var managers = []struct {
	bin  string
	args []string
	root bool
}{
	{"apt-get", []string{"install", "-y"}, true},
	{"dnf", []string{"install", "-y"}, true},
	{"pacman", []string{"-S", "--needed", "--noconfirm"}, true},
	{"zypper", []string{"--non-interactive", "install"}, true},
	{"apk", []string{"add"}, true},
	{"brew", []string{"install"}, false},
}

// LookPath and uid are variables so tests can fake a machine.
var (
	LookPath = exec.LookPath
	uid      = os.Getuid
)

// Check looks the tools up.
func Check(specs []Spec) []Tool {
	tools := make([]Tool, 0, len(specs))
	for _, s := range specs {
		t := Tool{Name: s.Name, OK: true, NeededFor: s.NeededFor}
		for _, p := range s.Programs {
			if _, err := LookPath(p); err != nil {
				t.OK = false
			}
		}
		if !t.OK {
			t.Install = installCommand(s.Packages)
		}
		tools = append(tools, t)
	}
	return tools
}

func installCommand(packages map[string]string) []string {
	for _, m := range managers {
		pkg := packages[m.bin]
		if pkg == "" {
			continue
		}
		if _, err := LookPath(m.bin); err != nil {
			continue
		}
		cmd := append(append([]string{m.bin}, m.args...), pkg)
		if m.root && uid() != 0 {
			cmd = append([]string{"sudo"}, cmd...)
		}
		return cmd
	}
	return nil
}

// Hint says how to install a missing tool, for a person.
func (t Tool) Hint() string {
	if len(t.Install) == 0 {
		return "install " + t.Name + " with your package manager"
	}
	return strings.Join(t.Install, " ")
}

// Print writes the report and returns the exit code: 1 when a tool is missing.
func Print(w io.Writer, tools []Tool, asJSON bool) int {
	code := 0
	for _, t := range tools {
		if !t.OK {
			code = 1
		}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"tools": tools})
		return code
	}
	for _, t := range tools {
		if t.OK {
			fmt.Fprintf(w, "ok       %s\n", t.Name)
		} else {
			fmt.Fprintf(w, "MISSING  %s (needed for %s)\n         %s\n", t.Name, t.NeededFor, t.Hint())
		}
	}
	return code
}
