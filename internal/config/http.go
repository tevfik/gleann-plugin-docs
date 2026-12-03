package config

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

// SettingsHandler is the settings API (GET/PUT /settings). It is Settings().Handler
// with one addition: the tesseract executable path is shown but cannot be changed
// over HTTP, because the plugin would run whatever program it names. A PUT that
// would change it is refused; the TUI, `config set`, the config file and
// GLEANN_TESSERACT_BIN still set it. (soffice and ort_lib have the same property
// and are left as they were.)
func SettingsHandler(authorized func(*http.Request) bool) http.Handler {
	inner := Settings().Handler(authorized)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && (authorized == nil || authorized(r)) {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err == nil {
				var req struct {
					Values map[string]any `json:"values"`
				}
				if json.Unmarshal(body, &req) == nil {
					if v, ok := req.Values["tesseract"]; ok && v != Load().Tesseract {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusForbidden)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"error": "the tesseract executable path cannot be changed over HTTP; use `gleann-plugin-docs config set tesseract <path>`, " +
								"edit " + Path() + ", or set GLEANN_TESSERACT_BIN",
						})
						return
					}
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body)) // oversize or malformed: the inner handler answers
		}
		inner.ServeHTTP(w, r)
	})
}
