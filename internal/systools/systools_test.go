package systools

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func fakeMachine(t *testing.T, user int, have ...string) {
	t.Helper()
	oldLook, oldUID := LookPath, uid
	t.Cleanup(func() { LookPath, uid = oldLook, oldUID })
	uid = func() int { return user }
	LookPath = func(n string) (string, error) {
		if slices.Contains(have, n) {
			return "/bin/" + n, nil
		}
		return "", exec.ErrNotFound
	}
}

var spec = []Spec{{Name: "tool", Programs: []string{"a", "b"}, NeededFor: "files",
	Packages: map[string]string{"apt-get": "tool-utils", "dnf": "tool", "brew": "tool"}}}

func TestInstallCommandFitsTheMachine(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  int
		have []string
		want string
	}{
		{"user with apt", 1000, []string{"apt-get", "brew", "a"}, "sudo apt-get install -y tool-utils"},
		{"root", 0, []string{"dnf"}, "dnf install -y tool"},
		{"brew needs no root", 501, []string{"brew"}, "brew install tool"},
		{"package manager without a known package", 1000, []string{"zypper"}, ""},
	} {
		fakeMachine(t, tc.uid, tc.have...)
		got := Check(spec)[0]
		if got.OK || strings.Join(got.Install, " ") != tc.want {
			t.Errorf("%s: %+v, want %q", tc.name, got, tc.want)
		}
		if got.Hint() == "" {
			t.Errorf("%s: no hint", tc.name)
		}
	}
}

func TestPrint(t *testing.T) {
	fakeMachine(t, 0, "a", "b")
	var out bytes.Buffer
	if code := Print(&out, Check(spec), false); code != 0 || !strings.HasPrefix(out.String(), "ok ") {
		t.Errorf("present: code %d, %q", code, out.String())
	}
	fakeMachine(t, 0, "a", "apt-get")
	out.Reset()
	code := Print(&out, Check(spec), true)
	var rep struct{ Tools []Tool }
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || code != 1 || len(rep.Tools) != 1 || rep.Tools[0].OK || len(rep.Tools[0].Install) != 4 {
		t.Errorf("missing: code %d, err %v, %+v", code, err, rep)
	}
}
