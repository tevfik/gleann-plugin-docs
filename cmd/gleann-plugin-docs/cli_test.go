package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
)

// asPlugin makes the test binary run main with its arguments.
const asPlugin = "GLEANN_DOCS_TEST_AS_PLUGIN"

func TestMain(m *testing.M) {
	if os.Getenv(asPlugin) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// plugin is a command that runs this plugin in a home of its own, with settings as its docs.json.
func plugin(t *testing.T, settings string, args ...string) *exec.Cmd {
	t.Helper()
	home := t.TempDir()
	file := filepath.Join(home, "docs.json")
	if err := os.WriteFile(file, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), asPlugin+"=1", "HOME="+home, "USERPROFILE="+home, "GLEANN_CONFIG_DIR=", config.ConfigEnv+"="+file,
		"GLEANN_DOCLING_VLM=0", "GLEANN_DOCLING_ONNX=0", "GLEANN_PLUGIN_TOKEN=", "GLEANN_DOCS_TOKEN=")
	return cmd
}

// The JSON of the command line names the format as the server does, and a bad settings file is reported.
func TestConvertCommandFormatAndConfigWarning(t *testing.T) {
	doc := filepath.Join(t.TempDir(), "Note.TXT")
	if err := os.WriteFile(doc, []byte("A short note."), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := plugin(t, `{"completed": true, "engine": "klingon"}`, "convert", doc, "--json")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	var res struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(out, &res); err != nil || len(res.Nodes) == 0 || res.Nodes[0]["format"] != "txt" {
		t.Errorf("%v: %s", err, out)
	}
	if !strings.Contains(stderr.String(), "klingon") {
		t.Errorf("the log does not name the bad setting: %s", stderr.String())
	}
}

// A settings file that is not used shows in /health; the plugin serves with the defaults.
func TestServeShowsABadSettingsFileInHealth(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := plugin(t, `{"completed": true,}`, "serve", "--port", fmt.Sprint(port))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var health map[string]any
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&health)
			resp.Body.Close()
		}
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	if msg, _ := health["config_error"].(string); !strings.Contains(msg, "not valid JSON") || health["ready"] != true || health["status"] != "ok" {
		t.Errorf("health = %v", health)
	}
}
