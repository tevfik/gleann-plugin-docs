package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/tevfik/gleann/modules/settings"
)

// LocalOnly lists the settings that name a program or shared library the plugin
// runs or loads (key: the environment variable that also sets it). They are
// shown by the settings API but cannot be changed over HTTP: a client that
// reaches /settings, for example a local process when the plugin runs without
// a token, could otherwise make the plugin execute or dlopen any file.
// `config set`, the config file, the environment and the local TUI still set them.
var LocalOnly = map[string]string{
	"tesseract": "GLEANN_TESSERACT_BIN", // executable
	"soffice":   "GLEANN_SOFFICE",       // executable
	"ort_lib":   "GLEANN_ORT_LIB",       // shared library, loaded with dlopen
}

// localOnlyHelp is appended to the help of those settings.
const localOnlyHelp = " Read-only over HTTP (the plugin runs or loads it): set it with `gleann-plugin-docs config set %s <path>`, in the config file or with %s."

// maxSettingsBody is the settings handler's own limit on a request body.
const maxSettingsBody = 1 << 20

// SettingsHandler is the settings API (GET/PUT /settings): Settings().Handler,
// except that a PUT which would change a LocalOnly setting is refused with 403.
// A value equal to the saved one passes, so a form that sends every field back works.
//
// The guard must read what the handler reads, so a PUT body is read once, under
// the handler's limit (413 above it), and must be exactly one JSON object with
// no duplicate keys (400 otherwise) before the same bytes are handed on:
// nothing the guard cannot parse reaches the handler.
func SettingsHandler(authorized func(*http.Request) bool) http.Handler {
	reg := Settings()
	inner := reg.Handler(authorized)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || (authorized != nil && !authorized(r)) {
			inner.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			inner.ServeHTTP(w, r) // it answers 415
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingsBody))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				refuse(w, http.StatusRequestEntityTooLarge, "the settings body is larger than 1 MiB")
			} else {
				refuse(w, http.StatusBadRequest, "reading the settings body: "+err.Error())
			}
			return
		}
		values, err := parseSettingsBody(body)
		if err != nil {
			refuse(w, http.StatusBadRequest, err.Error())
			return
		}
		if key := changedLocalOnly(reg, values); key != "" {
			refuse(w, http.StatusForbidden, "the "+key+" setting cannot be changed over HTTP; use `gleann-plugin-docs config set "+key+
				" <path>`, edit "+Path()+", or set "+LocalOnly[key])
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(w, r)
	})
}

func refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
}

// LocalOnlyKey maps a key to the LocalOnly entry it names (case-insensitively), or "".
func LocalOnlyKey(key string) string {
	for k := range LocalOnly {
		if strings.EqualFold(k, key) {
			return k
		}
	}
	return ""
}

// parseSettingsBody decodes the body the way the handler does (the "values"
// member is matched like a struct field, case-insensitively) and insists on a
// single object with no duplicate keys and nothing after it.
func parseSettingsBody(body []byte) (map[string]any, error) {
	bad := errors.New(`body must be one JSON object {"values":{...}} with no duplicate keys and nothing after it`)
	if t := bytes.TrimSpace(body); len(t) == 0 || t[0] != '{' {
		return nil, bad
	}
	if hasDuplicateKeys(body) {
		return nil, bad
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var req struct {
		Values map[string]any `json:"values"`
	}
	if err := dec.Decode(&req); err != nil {
		return nil, bad
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, bad // trailing data or a second document
	}
	return req.Values, nil
}

// hasDuplicateKeys reports a repeated member name (compared after unescaping)
// in any object of the document, or a document that does not tokenise.
func hasDuplicateKeys(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	var stack []map[string]bool // one set per open object; nil for an array
	var isKey []bool            // whether the next string in the container is a member name
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return false
		}
		if err != nil {
			return true
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				stack = append(stack, map[string]bool{})
				isKey = append(isKey, true)
			case '[':
				stack = append(stack, nil)
				isKey = append(isKey, false)
			default:
				stack, isKey = stack[:len(stack)-1], isKey[:len(isKey)-1]
				if n := len(isKey); n > 0 && stack[n-1] != nil {
					isKey[n-1] = true // a member value ended: the next string is a name
				}
				continue
			}
			continue
		case string:
			if n := len(stack); n > 0 && stack[n-1] != nil && isKey[n-1] {
				if stack[n-1][v] {
					return true
				}
				stack[n-1][v] = true
				isKey[n-1] = false
				continue
			}
		}
		if n := len(stack); n > 0 && stack[n-1] != nil {
			isKey[n-1] = true // a scalar member value ended
		}
	}
}

// changedLocalOnly returns the LocalOnly key named by a member of values
// (compared case-insensitively) whose value differs from the saved one, or "".
func changedLocalOnly(reg *settings.Registry[Config], values map[string]any) string {
	cur := Load()
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		key := LocalOnlyKey(name)
		if key == "" {
			continue
		}
		saved := ""
		for _, f := range reg.Fields {
			if f.Key == key {
				if p, ok := f.Bind(cur).(*string); ok {
					saved = *p
				}
			}
		}
		if values[name] != saved {
			return key
		}
	}
	return ""
}
