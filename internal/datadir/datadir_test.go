package datadir

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDirAndPath(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	for env, want := range map[string]string{
		"":       filepath.Join(h, ".gleann"),
		"~":      h,
		"~/data": filepath.Join(h, "data"),
		"/abs":   "/abs",
	} {
		t.Setenv(Env, env)
		if got := Dir(); got != want {
			t.Errorf("%s=%q: Dir = %q, want %q", Env, env, got, want)
		}
	}

	t.Setenv(Env, "~/data")
	cur, old := filepath.Join(h, "data", "models", "m"), filepath.Join(h, ".gleann", "models", "m")
	if got := Path("models", "m"); got != cur {
		t.Errorf("nothing exists: %q", got)
	}
	for _, step := range []string{old, cur} { // the configured directory wins once it has the file
		if err := os.MkdirAll(step, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := Path("models", "m"); got != step {
			t.Errorf("Path = %q, want %q", got, step)
		}
	}
}
