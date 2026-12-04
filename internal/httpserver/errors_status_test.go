package httpserver

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/engine"
	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

// 422 is only for "this document cannot be read"; a failure of the service is 500, an unavailable one 503.
func TestServiceFailuresAreNot422(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"page cannot be read", fmt.Errorf("%w: OCR failed on page 2 of a.pdf", engine.ErrPageUnreadable), http.StatusUnprocessableEntity},
		{"damaged PDF", fmt.Errorf("%w: pdf rendering failed", engine.ErrCorruptInput), http.StatusUnprocessableEntity},
		{"VLM cannot load", fmt.Errorf("%w: failed to lazy-load VLM: bad model", engine.ErrInternal), http.StatusInternalServerError},
		{"service fault beside a document fault", fmt.Errorf("%w: %w", engine.ErrInternal, engine.ErrBackendUnavailable), http.StatusInternalServerError},
		{"stage server failed", fmt.Errorf("%w: OCR failed on a.png", engine.ErrBackendUnavailable), http.StatusServiceUnavailable},
		{"disk full while rendering", fmt.Errorf("%w: pdf rendering failed: Could not write image", engine.ErrInternal), http.StatusInternalServerError},
	}
	for _, c := range cases {
		srv := New(&failEngine{err: c.err}, 8765)
		rec := post(t, srv, "a.txt", []byte("x"))
		if rec.Code != c.want {
			t.Errorf("%s: got %d, want %d: %s", c.name, rec.Code, c.want, rec.Body)
		}
	}
}

// m-b end to end: a picture whose stage answers 400 is a 422, an unavailable stage a 503, a failing stage server a
// 503; none of them is a 500 and none returns a document.
func TestStandalonePictureStatusByStageAnswer(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   int
	}{
		{"input refused", http.StatusBadRequest, http.StatusUnprocessableEntity},
		{"unprocessable", http.StatusUnprocessableEntity, http.StatusUnprocessableEntity},
		{"model error", http.StatusInternalServerError, http.StatusServiceUnavailable},
		{"request timeout", http.StatusRequestTimeout, http.StatusServiceUnavailable},
		{"method not allowed", http.StatusMethodNotAllowed, http.StatusInternalServerError},
		{"conflict", http.StatusConflict, http.StatusInternalServerError},
		{"malformed answer", http.StatusOK, http.StatusServiceUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := oiptest.New(t, oiptest.Models())
			fake.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/infer") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(c.status)
					if c.status == http.StatusOK {
						_, _ = w.Write([]byte(`<html>a proxy error page</html>`))
						return true
					}
					_, _ = w.Write([]byte(`{"error":"bad input"}`))
					return true
				}
				return false
			}
			srv := remoteServerAt(t, fake.URL, "", "error")
			rec := post(t, srv, "scan.png", scanPNG(t))
			if rec.Code != c.want || strings.Contains(rec.Body.String(), `"markdown"`) {
				t.Fatalf("got %d, want %d: %s", rec.Code, c.want, rec.Body)
			}
		})
	}
}
