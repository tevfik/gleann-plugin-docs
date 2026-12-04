package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/engine"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

var absPathRe = regexp.MustCompile(`(^|[\s"'(=])(/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)+|[A-Za-z]:\\)`)

// Error bodies reach the client and the end user: file names only, no directory of the server.
func TestErrorBodiesCarryNoAbsolutePath(t *testing.T) {
	tmp := os.TempDir()
	home := "/home/alice/.gleann/models"
	leaks := []struct {
		name string
		err  error
	}{
		{"missing model file", fmt.Errorf("%w: layout: the local fallback is not available (docparser model not found: missing: %s/layout_publaynet.onnx; GLEANN_ORT_LIB=/usr/lib/libonnxruntime.so: stat /usr/lib/libonnxruntime.so: no such file or directory)", engine.ErrBackendUnavailable, home)},
		{"outage with a model path", fmt.Errorf("%w: %w: model %s/det.onnx", engine.ErrBackendUnavailable, oip.ErrInferUnavailable, home)},
		{"temp path", fmt.Errorf("%w: open %s/gleann_docling_pdf_123/page-1.png: boom", engine.ErrInternal, tmp)},
		{"page error", fmt.Errorf("%w: OCR failed on page 1 of a.pdf: read /var/lib/gleann/spool/up-9.pdf: boom", engine.ErrPageUnreadable)},
		{"windows path", fmt.Errorf("%w: C:\\Users\\alice\\AppData\\gleann\\models\\det.onnx not found", engine.ErrBackendUnavailable)},
		{"plain 500", errors.New("write /srv/gleann/tmp/x.png: no space left on device")},
	}
	for _, c := range leaks {
		srv := New(&failEngine{err: c.err}, 8765)
		rec := post(t, srv, "a.txt", []byte("x"))
		var body struct{ Error string }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v: %s", c.name, err, rec.Body)
		}
		if absPathRe.MatchString(body.Error) || strings.Contains(body.Error, tmp+"/") || strings.Contains(body.Error, "/home/alice") {
			t.Errorf("%s: the body has a path (%d): %s", c.name, rec.Code, body.Error)
		}
		if !strings.Contains(body.Error, ".onnx") && !strings.Contains(body.Error, ".png") && !strings.Contains(body.Error, ".pdf") &&
			!strings.Contains(body.Error, ".so") && !strings.Contains(body.Error, "space left") {
			t.Errorf("%s: the file name is gone too: %s", c.name, body.Error)
		}
	}
	// The real 503 of an engine whose local fallback is missing.
	for _, mode := range []string{"local", "error"} {
		srv := remoteServerAt(t, closedURL(t), "", mode)
		rec := post(t, srv, "scan.png", scanPNG(t))
		if rec.Code != http.StatusServiceUnavailable || absPathRe.MatchString(rec.Body.String()) || strings.Contains(rec.Body.String(), tmp) {
			t.Errorf("%s: %d %s", mode, rec.Code, rec.Body)
		}
	}
}

func TestMaskPaths(t *testing.T) {
	cases := [][2]string{
		{"stat /usr/lib/libonnxruntime.so: no such file", "stat libonnxruntime.so: no such file"},
		{"GLEANN_ORT_LIB=/opt/ort/lib.so: stat", "GLEANN_ORT_LIB=lib.so: stat"},
		{"(missing: /home/a/.gleann/models/det.onnx; next)", "(missing: det.onnx; next)"},
		{`open "/srv/x/y.png": denied`, `open "y.png": denied`},
		{`C:\Users\a\m\det.onnx missing`, "det.onnx missing"},
		// spaces in a path
		{"read /home/alice/My Documents/secret plan.pdf: boom", "read secret plan.pdf: boom"},
		{`load C:\Program Files\gleann\onnxruntime.dll failed`, "load onnxruntime.dll failed"},
		{`open C:\Users\First Last\.gleann\models\det.onnx: denied`, "open det.onnx: denied"},
		// after other punctuation, schemes, UNC, home
		{"failed:/opt/x/model.onnx", "failed:model.onnx"},
		{"missing `/opt/x/model.onnx`", "missing `model.onnx`"},
		{"<file /var/lib/gleann/up.pdf>", "<file up.pdf>"},
		{"see file:///opt/gleann/models/det.onnx now", "see det.onnx now"},
		{`share \\fileserver\docs\plans\a.pdf gone`, "share a.pdf gone"},
		{"under ~/.gleann/models", "under models"},
		{"opened ~/docs/a.txt", "opened a.txt"},
		{"/opt/ort", "ort"},
		{`opened D:/x/det.onnx now`, "opened det.onnx now"},
		// not paths
		{"GET /v2/models/det/versions/1.2 answered 404", "GET /v2/models/det/versions/1.2 answered 404"},
		{"GET /api/v1.0 failed", "GET /api/v1.0 failed"},
		{"POST /v2/models/layout/infer failed", "POST /v2/models/layout/infer failed"},
		{"GET /v2/health/ready answered 503", "GET /v2/health/ready answered 503"},
		{`pattern a:\d+ did not match`, `pattern a:\d+ did not match`},
		{"rate 10 /s", "rate 10 /s"},
		{"dial tcp 127.0.0.1:9: refused, http://h:1/v2/models/x", "dial tcp 127.0.0.1:9: refused, http://h:1/v2/models/x"},
		{"model ibm-granite/granite-docling-258M and org/model, and/or 3/4", "model ibm-granite/granite-docling-258M and org/model, and/or 3/4"},
		{"HTTP 4xx / 5xx and a/b", "HTTP 4xx / 5xx and a/b"},
		{"page 3 of report.pdf could not be read", "page 3 of report.pdf could not be read"},
	}
	for _, c := range cases {
		if got := maskPaths(c[0]); got != c[1] {
			t.Errorf("maskPaths(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
