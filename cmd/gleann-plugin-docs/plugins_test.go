package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/httpserver"
)

func pluginsHome(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".gleann", "plugins.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func readRegistry(t *testing.T, path string) (map[string]any, map[string]map[string]any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("%v in %s", err, data)
	}
	byName := map[string]map[string]any{}
	for _, e := range top["plugins"].([]any) {
		m := e.(map[string]any)
		byName[m["name"].(string)] = m
	}
	return top, byName
}

const sharedRegistry = `{"note":"mine","plugins":[
 {"name":"gleann-sound","url":"http://localhost:8766","token":"t-sound","future":{"a":1}},
 {"name":"gleann-plugin-docs","url":"http://localhost:9999","token":"t-docs","timeout":5}]}`

func TestInstallKeepsWhatOthersWrote(t *testing.T) {
	path := pluginsHome(t, sharedRegistry)
	if err := installPlugin(8765); err != nil {
		t.Fatal(err)
	}
	top, plugins := readRegistry(t, path)
	if top["note"] != "mine" || len(plugins) != 2 {
		t.Errorf("registry = %v", top)
	}
	if s := plugins["gleann-sound"]; s["token"] != "t-sound" || s["future"] == nil {
		t.Errorf("the entry of another plugin changed: %v", s)
	}
	d := plugins[httpserver.PluginName]
	if d["token"] != "t-docs" || d["url"] != "http://localhost:8765" || d["timeout"] != float64(httpserver.TimeoutSec) {
		t.Errorf("own entry = %v", d)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, the file can hold tokens", fi.Mode())
	}
	if left, _ := filepath.Glob(path + ".*"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}

	if err := uninstallPlugin(); err != nil {
		t.Fatal(err)
	}
	top, plugins = readRegistry(t, path)
	if top["note"] != "mine" || len(plugins) != 1 || plugins["gleann-sound"]["token"] != "t-sound" {
		t.Errorf("after uninstall: %v", top)
	}
}

func TestInstallLeavesADamagedRegistryAlone(t *testing.T) {
	for _, content := range []string{`{"plugins":[{"name":"gleann-sound"},]}`, `{"plugins":{}}`} {
		path := pluginsHome(t, content)
		if installPlugin(8765) == nil || uninstallPlugin() == nil {
			t.Errorf("%s: no error", content)
		}
		if b, _ := os.ReadFile(path); string(b) != content {
			t.Errorf("%s was overwritten with %s", content, b)
		}
	}
}

func TestInstallStartsARegistryAndFollowsALink(t *testing.T) {
	path := pluginsHome(t, "")
	if err := uninstallPlugin(); err != nil {
		t.Errorf("uninstall without a registry: %v", err)
	}
	target := filepath.Join(t.TempDir(), "dotfiles.json")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip(err)
	}
	if err := installPlugin(8765); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v %v", fi, err)
	}
	if _, plugins := readRegistry(t, target); plugins[httpserver.PluginName] == nil {
		t.Errorf("not registered: %v", plugins)
	}
}

// gleann reads plugins.json from GLEANN_CONFIG_DIR when that is set.
func TestInstallFollowsConfigDir(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GLEANN_CONFIG_DIR", dir)
	if err := installPlugin(8765); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "plugins.json")
	if _, byName := readRegistry(t, path); byName["gleann-plugin-docs"] == nil {
		t.Error("the plugin is not registered in GLEANN_CONFIG_DIR")
	}
	if _, err := os.Stat(filepath.Join(home, ".gleann")); err == nil {
		t.Error("~/.gleann was created")
	}
	if err := uninstallPlugin(); err != nil {
		t.Fatal(err)
	}
	if _, byName := readRegistry(t, path); byName["gleann-plugin-docs"] != nil {
		t.Error("uninstall left the entry")
	}
}

// update runs "install --refresh" with the new program.
func TestRefreshKeepsWhatTheUserSet(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GLEANN_CONFIG_DIR", dir)
	path := filepath.Join(dir, "plugins.json")
	if _, err := refreshPlugin(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a registry was created for a plugin that is not registered")
	}
	in := `{"x":1,"plugins":[{"name":"other","url":"http://localhost:1"},{"name":"gleann-plugin-docs","url":"http://localhost:9999","command":["/my/wrapper"],"timeout":77,"token":"t","version":"0.0.1","extensions":[".old"]}]}`
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := refreshPlugin(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		X       int `json:"x"`
		Plugins []struct {
			Name, URL, Token, Version string
			Command, Extensions       []string
			Timeout                   int
		} `json:"plugins"`
	}
	if err := json.Unmarshal(data, &got); err != nil || len(got.Plugins) != 2 || got.X != 1 {
		t.Fatalf("%v: %s", err, data)
	}
	p := got.Plugins[1]
	if p.URL != "http://localhost:9999" || p.Token != "t" || p.Timeout != 77 || len(p.Command) != 1 || p.Command[0] != "/my/wrapper" {
		t.Errorf("a setting of the user changed: %s", data)
	}
	if p.Version != httpserver.PluginVersion || len(p.Extensions) != len(httpserver.SupportedExts) {
		t.Errorf("version or file types are old: %s", data)
	}
}
