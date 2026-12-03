package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
)

func TestStopGraceAndDrainTimeout(t *testing.T) {
	cases := []struct {
		env       string
		grace     time.Duration
		wantDrain time.Duration
	}{
		{"", 10 * time.Second, 9 * time.Second},
		{"30s", 30 * time.Second, 29 * time.Second},
		{"1s", time.Second, 500 * time.Millisecond},
		{"bogus", 10 * time.Second, 9 * time.Second},
		{"-5s", 10 * time.Second, 9 * time.Second},
	}
	for _, c := range cases {
		g := stopGrace(c.env)
		if g != c.grace {
			t.Errorf("stopGrace(%q) = %v, want %v", c.env, g, c.grace)
		}
		if d := drainTimeout(g); d != c.wantDrain {
			t.Errorf("drainTimeout(%v) = %v, want %v", g, d, c.wantDrain)
		}
		if drainTimeout(g) >= g {
			t.Errorf("drain %v must stay under the grace %v", drainTimeout(g), g)
		}
	}
}

// capture runs f with standard output and error redirected and returns what it printed.
func capture(t *testing.T, f func() int) (string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	code := f()
	os.Stdout, os.Stderr = oldOut, oldErr
	w.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(r)
	return b.String(), code
}

func TestConfigCommandNeverPrintsTheKey(t *testing.T) {
	t.Setenv(config.ConfigEnv, filepath.Join(t.TempDir(), "docs.json"))
	const key = "cli-key-0123456789"
	if out, code := capture(t, func() int { return runConfig([]string{"set", "infer_url", "https://a.example"}) }); code != 0 {
		t.Fatalf("set url: %d %s", code, out)
	}
	out, code := capture(t, func() int { return runConfig([]string{"set", "infer_token", key}) })
	if code != 0 || strings.Contains(out, key) || !strings.Contains(out, "(set)") {
		t.Fatalf("set token: %d %q", code, out)
	}
	out, _ = capture(t, func() int { return runConfig([]string{"show"}) })
	if strings.Contains(out, key) || !strings.Contains(out, config.Redacted) {
		t.Errorf("config show = %s", out)
	}
	if got := config.Load().InferToken; got != key {
		t.Errorf("saved key = %q", got)
	}
	// A rejected key is not echoed either.
	out, code = capture(t, func() int { return runConfig([]string{"set", "infer_token", "a\nb" + key}) })
	if code == 0 || strings.Contains(out, key) {
		t.Errorf("bad key: %d %q", code, out)
	}
	// Moving the address removes the key and says so.
	out, code = capture(t, func() int { return runConfig([]string{"set", "infer_url", "https://other.example"}) })
	if code != 0 || !strings.Contains(out, "key was removed") || config.Load().InferToken != "" {
		t.Errorf("move: %d %q", code, out)
	}
}
