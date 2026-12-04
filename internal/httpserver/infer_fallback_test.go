package httpserver

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/oip/oiptest"
)

func closedURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

// With the server unreachable /health says so and names the fallback mode, next to the fields it always had; and a
// conversion that needs OCR is a 503 with Retry-After and no document, in both modes (the model directory of the test
// holds the character list only, so the local fallback has nothing to run).
func TestHealthAndConvertWhenTheServerIsUnreachable(t *testing.T) {
	for _, mode := range []string{"local", "error"} {
		t.Run(mode, func(t *testing.T) {
			srv := remoteServerAt(t, closedURL(t), "", mode)
			h := healthOf(t, srv)
			inf, _ := h["inference"].(map[string]any)
			if inf["remote"] != "unreachable" || inf["fallback"] != mode || inf["ready"] != false || inf["reason"] != "unreachable" || inf["wire"] != "json" {
				t.Fatalf("inference = %v", inf)
			}
			if _, ok := inf["stages"].(map[string]any); !ok || h["status"] != "ok" {
				t.Errorf("health = %v", h)
			}
			if _, has := inf["fallback_ready"]; has != (mode == "local") {
				t.Errorf("fallback_ready in %s mode: %v", mode, inf)
			}
			w := post(t, srv, "scan.png", scanPNG(t))
			if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), `"markdown"`) {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
			if n, _ := strconv.Atoi(w.Header().Get("Retry-After")); n < 5 {
				t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
			}
			if mode == "error" && !strings.Contains(w.Body.String(), "infer_fallback=error") {
				t.Errorf("the message does not say why: %s", w.Body)
			}
			if mode == "local" && !strings.Contains(w.Body.String(), "local fallback is not available") {
				t.Errorf("the message does not name the fallback: %s", w.Body)
			}
		})
	}
}

func TestHealthWithTheServerUpReportsReadyAndTheMode(t *testing.T) {
	fake := oiptest.New(t, oiptest.Models())
	srv := remoteServerAt(t, fake.URL, "", "")
	inf, _ := healthOf(t, srv)["inference"].(map[string]any)
	if inf["remote"] != "ready" || inf["fallback"] != "local" || inf["ready"] != true {
		t.Errorf("inference = %v", inf)
	}
	if inf["fallback_ready"] != false { // the character list is all the test directory holds
		t.Errorf("fallback_ready = %v", inf["fallback_ready"])
	}
	if miss, _ := inf["fallback_missing"].([]any); len(miss) != 4 {
		t.Errorf("fallback_missing = %v", inf["fallback_missing"])
	}
}
