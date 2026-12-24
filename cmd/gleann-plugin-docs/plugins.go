package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/tevfik/gleann-plugin-docs/internal/datadir"
	"github.com/tevfik/gleann-plugin-docs/internal/httpserver"
)

// pluginsFile is gleann's plugin registry, which every plugin's installer and
// the user edit too. Only this plugin's own entry is interpreted; all other
// entries and fields are carried over as they are.
type pluginsFile struct {
	path    string // with symbolic links resolved
	fields  map[string]json.RawMessage
	entries []json.RawMessage
}

// readPlugins reads plugins.json in the directory gleann uses; a missing or empty file is an empty
// registry. A file that does not parse is an error, so it is never overwritten.
func readPlugins() (*pluginsFile, error) {
	pf := &pluginsFile{
		path:   filepath.Join(datadir.Dir(), "plugins.json"),
		fields: map[string]json.RawMessage{},
	}
	// The file is replaced by a rename, which would turn a link into a file.
	if p, err := filepath.EvalSymlinks(pf.path); err == nil {
		pf.path = p
	} else if _, lerr := os.Lstat(pf.path); lerr == nil || !errors.Is(err, fs.ErrNotExist) {
		return nil, err // for example a link to a file that is gone
	}
	data, err := os.ReadFile(pf.path)
	if errors.Is(err, fs.ErrNotExist) {
		return pf, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return pf, nil
	}
	if err := json.Unmarshal(data, &pf.fields); err != nil {
		return nil, fmt.Errorf("%s is not valid, fix or remove it first: %w", pf.path, err)
	}
	if pf.fields == nil { // the file says null
		pf.fields = map[string]json.RawMessage{}
	}
	if raw, ok := pf.fields["plugins"]; ok {
		if err := json.Unmarshal(raw, &pf.entries); err != nil {
			return nil, fmt.Errorf("%s: \"plugins\" is not a list, fix or remove it first: %w", pf.path, err)
		}
	}
	return pf, nil
}

// write replaces the file in one step. It can hold plugin tokens, so only the
// user may read it.
func (pf *pluginsFile) write() error {
	if pf.entries == nil {
		pf.entries = []json.RawMessage{}
	}
	list, err := json.Marshal(pf.entries)
	if err != nil {
		return err
	}
	pf.fields["plugins"] = list
	out, err := json.MarshalIndent(pf.fields, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(pf.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "plugins.json.*.tmp") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op after the rename
	if _, err := f.Write(append(out, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), pf.path)
}

// takeOwn removes this plugin's entries (also under its old name) and, when url
// is not empty, any other entry registered for that address. It returns the
// fields of the first entry of its own, or an empty map.
func (pf *pluginsFile) takeOwn(url string) map[string]json.RawMessage {
	own := map[string]json.RawMessage{}
	var rest []json.RawMessage
	for _, raw := range pf.entries {
		var p struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		_ = json.Unmarshal(raw, &p) // an entry we cannot read is not ours
		switch {
		case p.Name == httpserver.PluginName || p.Name == "gleann-docs":
			if len(own) == 0 {
				_ = json.Unmarshal(raw, &own)
			}
		case url != "" && p.URL == url:
		default:
			rest = append(rest, raw)
		}
	}
	pf.entries = rest
	return own
}

func installPlugin(port int) error {
	execPath, err := os.Executable()
	if err != nil {
		return err
	}
	pf, err := readPlugins()
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://localhost:%d", port)
	entry := pf.takeOwn(url) // keeps what we do not set, such as a token
	for k, v := range map[string]any{
		"name":           httpserver.PluginName,
		"url":            url,
		"command":        []string{execPath, "--serve", "--port", fmt.Sprint(port)},
		"capabilities":   httpserver.Capabilities,
		"extensions":     httpserver.SupportedExts,
		"timeout":        httpserver.TimeoutSec,
		"version":        httpserver.PluginVersion,
		"schema_version": httpserver.SchemaVersion,
		"priority":       10, // above other plugins for the same formats
	} {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		entry[k] = raw
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	pf.entries = append(pf.entries, raw)
	return pf.write()
}

// refreshPlugin brings the registered entry up to date after this program was
// replaced: what depends on the version, and nothing the user may have changed.
// Without an entry it does nothing.
func refreshPlugin() (bool, error) {
	pf, err := readPlugins()
	if err != nil {
		return false, err
	}
	for i, raw := range pf.entries {
		entry := map[string]json.RawMessage{}
		var name string
		if json.Unmarshal(raw, &entry) != nil || json.Unmarshal(entry["name"], &name) != nil || name != httpserver.PluginName {
			continue
		}
		for k, v := range map[string]any{
			"capabilities":   httpserver.Capabilities,
			"extensions":     httpserver.SupportedExts,
			"version":        httpserver.PluginVersion,
			"schema_version": httpserver.SchemaVersion,
		} {
			if entry[k], err = json.Marshal(v); err != nil {
				return false, err
			}
		}
		if pf.entries[i], err = json.Marshal(entry); err != nil {
			return false, err
		}
		return true, pf.write()
	}
	return false, nil
}

func uninstallPlugin() error {
	pf, err := readPlugins()
	if err != nil {
		return err
	}
	before := len(pf.entries)
	pf.takeOwn("")
	if len(pf.entries) == before {
		return nil
	}
	return pf.write()
}
