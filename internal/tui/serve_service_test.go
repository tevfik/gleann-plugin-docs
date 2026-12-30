package tui

import (
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/datadir"
)

func TestServeServiceQuoting(t *testing.T) {
	if got := quoteSystemd("plain"); got != "plain" {
		t.Errorf("quoteSystemd(plain) = %q", got)
	}
	if got := quoteSystemd(`/home/a b/bin "x"`); got != `"/home/a b/bin \"x\""` {
		t.Errorf("quoteSystemd = %q", got)
	}
	if got := xmlEscape("a&b<c>"); got != "a&amp;b&lt;c&gt;" {
		t.Errorf("xmlEscape = %q", got)
	}
}

func TestServeMenuItemIsToggle(t *testing.T) {
	it := serveMenuItem(DefaultServePort)
	if !strings.HasPrefix(it.title, "Serve (") {
		t.Errorf("serve item title %q should show Enable/Disable", it.title)
	}
}

// A service does not see the variables of the shell that enabled it.
func TestServiceDefinitionKeepsTheConfigDirectory(t *testing.T) {
	t.Setenv(datadir.Env, "")
	args := ServeArgs(DefaultServePort)
	if u := serveSvc.systemdUnit("/opt/docs", args); !strings.Contains(u, "\nExecStart=/opt/docs serve --port 8765\n") || strings.Contains(u, "Environment") {
		t.Errorf("unit:\n%s", u)
	}
	if p := serveSvc.launchdPlist("/opt/docs", args); strings.Contains(p, "EnvironmentVariables") {
		t.Errorf("plist:\n%s", p)
	}
	t.Setenv(datadir.Env, "/data/my %h&co")
	if u := serveSvc.systemdUnit("/opt/docs", args); !strings.Contains(u, "\nEnvironment=\"GLEANN_CONFIG_DIR=/data/my %%h&co\"\n") {
		t.Errorf("unit without the config directory:\n%s", u)
	}
	if p := serveSvc.launchdPlist("/opt/docs", args); !strings.Contains(p, "<key>GLEANN_CONFIG_DIR</key>\n\t\t<string>/data/my %h&amp;co</string>") {
		t.Errorf("plist without the config directory:\n%s", p)
	}
}
