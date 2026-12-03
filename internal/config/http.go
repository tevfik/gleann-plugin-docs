package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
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

// NeedsToken lists the settings that decide where document images are sent and
// with which credential (key: the environment variable that also sets it). They
// can be read and, with the plugin's access token, changed over HTTP. Without a
// configured token any local process that reaches /settings could point the
// plugin at a server of its choice, so a change is refused (403) then. A value
// equal to the saved one passes, so a form that sends every field back works.
var NeedsToken = map[string]string{
	"infer_url":             docparser.InferURLEnv,
	"infer_stages":          docparser.InferStagesEnv,
	"infer_token":           docparser.InferTokenEnv,
	"infer_token_file":      docparser.InferTokenFileEnv,
	"infer_auth_header":     docparser.InferAuthHeaderEnv,
	"infer_allow_plaintext": docparser.InferAllowPlainEnv,
}

// tokenKey is the secret among them: the form shows it as empty, so "" means
// "unchanged" and anything else is a new key.
const tokenKey = "infer_token"

// localOnlyHelp is appended to the help of those settings.
const localOnlyHelp = " Read-only over HTTP (the plugin runs or loads it): set it with `gleann-plugin-docs config set %s <path>`, in the config file or with %s."

// maxSettingsBody is the settings handler's own limit on a request body.
const maxSettingsBody = 1 << 20

// SettingsHandler is the settings API (GET/PUT /settings): Settings().Handler,
// except that a PUT which would change a LocalOnly setting is refused with 403,
// and so is one that changes a NeedsToken setting unless tokenPresented says the
// request carries the plugin's access token. A value equal to the saved one
// passes, so a form that sends every field back works.
//
// The guard must read what the handler reads, so a PUT body is read once, under
// the handler's limit (413 above it), and must be exactly one JSON object with
// no duplicate keys (400 otherwise) before it is handed on: nothing the guard
// cannot parse reaches the handler. The only change the guard makes to a body is
// removing an empty key member (the form's way of saying "unchanged"); it then
// forwards its own encoding of what it parsed, the "values" and "revision" the
// handler would have read. When the update moves the inference address and so
// removes the saved key, the response gains a "notice".
func SettingsHandler(authorized, tokenPresented func(*http.Request) bool) http.Handler {
	reg := Settings()
	inner := reg.Handler(authorized)
	var mu sync.Mutex // the check and the update it guards are one step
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
		req, err := parseSettingsBody(body)
		if err != nil {
			refuse(w, http.StatusBadRequest, err.Error())
			return
		}
		if key := changedLocalOnly(reg, req.Values); key != "" {
			refuse(w, http.StatusForbidden, "the "+key+" setting cannot be changed over HTTP; use `gleann-plugin-docs config set "+key+
				" <path>`, edit "+Path()+", or set "+LocalOnly[key])
			return
		}
		mu.Lock()
		defer mu.Unlock()
		cur := Load()
		changed, unchangedKey := changedNeedsToken(reg, cur, req.Values)
		if changed != "" && (tokenPresented == nil || !tokenPresented(r)) {
			refuse(w, http.StatusForbidden, "the "+changed+" setting decides where document images are sent and with which key, so changing it over HTTP "+
				"needs the plugin's access token (start the plugin with GLEANN_PLUGIN_TOKEN or --token and send it as a bearer token); "+
				"without one use `gleann-plugin-docs config set "+changed+" <value>`, edit "+Path()+", or set "+NeedsToken[changed])
			return
		}
		if len(unchangedKey) > 0 {
			for _, name := range unchangedKey {
				delete(req.Values, name)
			}
			body, err = json.Marshal(req)
			if err != nil {
				refuse(w, http.StatusInternalServerError, "encoding the settings body")
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		nw := &captureWriter{header: http.Header{}}
		inner.ServeHTTP(nw, r)
		nw.flushTo(w, KeyDropNoticeFor(cur))
	})
}

// KeyDropNoticeFor compares the saved config now with before.
func KeyDropNoticeFor(before *Config) string { return KeyDropNotice(before, Load()) }

// captureWriter holds the handler's answer so that a notice can be added to it.
type captureWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (c *captureWriter) Header() http.Header { return c.header }
func (c *captureWriter) WriteHeader(code int) {
	if c.code == 0 {
		c.code = code
	}
}
func (c *captureWriter) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.code = http.StatusOK
	}
	return c.body.Write(b)
}

// flushTo copies the answer to w; on a 200 with a JSON object and a notice, the
// object gains a "notice" member.
func (c *captureWriter) flushTo(w http.ResponseWriter, notice string) {
	if c.code == 0 {
		c.code = http.StatusOK
	}
	data := c.body.Bytes()
	if c.code == http.StatusOK && notice != "" {
		var obj map[string]any
		if json.Unmarshal(data, &obj) == nil && obj != nil {
			obj["notice"] = notice
			if out, err := json.Marshal(obj); err == nil {
				data = append(out, '\n')
			}
		}
	}
	for k, v := range c.header {
		w.Header()[k] = v
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(c.code)
	_, _ = w.Write(data)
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

// settingsRequest is the body as the handler reads it (members are matched
// like struct fields, case-insensitively).
type settingsRequest struct {
	Values   map[string]any `json:"values"`
	Revision string         `json:"revision,omitempty"`
}

// parseSettingsBody decodes the body the way the handler does and insists on a
// single object with no duplicate keys and nothing after it.
func parseSettingsBody(body []byte) (*settingsRequest, error) {
	bad := errors.New(`body must be one JSON object {"values":{...}} with no duplicate keys and nothing after it`)
	if t := bytes.TrimSpace(body); len(t) == 0 || t[0] != '{' {
		return nil, bad
	}
	if hasDuplicateKeys(body) {
		return nil, bad
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var req settingsRequest
	if err := dec.Decode(&req); err != nil {
		return nil, bad
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, bad // trailing data or a second document
	}
	return &req, nil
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

// NeedsTokenKey maps a key to the NeedsToken entry it names (case-insensitively), or "".
func NeedsTokenKey(key string) string {
	for k := range NeedsToken {
		if strings.EqualFold(k, key) {
			return k
		}
	}
	return ""
}

// changedNeedsToken returns the first NeedsToken key (in name order) that the
// request changes, and the member names that are the form's empty key, which
// mean "unchanged" and are removed from the body. Any non-empty key is a
// change: it is not compared with the saved one, which would let a caller
// without the token learn the key by guessing.
func changedNeedsToken(reg *settings.Registry[Config], cur *Config, values map[string]any) (changed string, emptyKey []string) {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		key := NeedsTokenKey(name)
		if key == "" {
			continue
		}
		if key == tokenKey {
			if v, ok := values[name].(string); ok && v == "" {
				emptyKey = append(emptyKey, name)
				continue
			}
			if changed == "" {
				changed = key
			}
			continue
		}
		var saved any
		for _, f := range reg.Fields {
			if f.Key == key {
				switch p := f.Bind(cur).(type) {
				case *string:
					saved = *p
				case *bool:
					saved = *p
				}
			}
		}
		if values[name] != saved && changed == "" {
			changed = key
		}
	}
	return changed, emptyKey
}
