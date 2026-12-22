package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// readerEngine panics on files whose content holds "bad" and counts the conversions running at once.
type readerEngine struct {
	running, peak    atomic.Int64
	hold             chan struct{} // when set, each conversion waits for it
	unloads, reloads atomic.Int64
	empty            bool
}

func (e *readerEngine) UnloadIdle() bool {
	e.unloads.Add(1)
	return true
}

func (e *readerEngine) EnsureReady() {
	e.reloads.Add(1)
}

func (e *readerEngine) Convert(ctx context.Context, filePath string) (string, int, error) {
	n := e.running.Add(1)
	defer e.running.Add(-1)
	for {
		p := e.peak.Load()
		if n <= p || e.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if b, _ := os.ReadFile(filePath); strings.Contains(string(b), "bad") {
		panic("a bug in a parser")
	}
	if e.hold != nil {
		select {
		case <-e.hold:
		case <-ctx.Done():
			return "", 0, ctx.Err()
		}
	}
	if e.empty {
		return "", 0, nil
	}
	return "# Title\n\nText of " + filePath, 1, nil
}
func (e *readerEngine) IsAvailable() bool   { return true }
func (e *readerEngine) BackendName() string { return "reader-test" }
func (e *readerEngine) Close() error        { return nil }

func upload(t *testing.T, h http.Handler, name string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", name)
	_, _ = fw.Write([]byte("contents of " + name))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "http://127.0.0.1/convert", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// A file that makes the engine panic fails alone; the reader keeps converting the next files, and /health counts
// both.
func TestReaderSurvivesPanickingFile(t *testing.T) {
	eng := &readerEngine{}
	s := New(eng, 0)
	h := s.Handler()
	if w := upload(t, h, "bad.txt"); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "panic") {
		t.Fatalf("bad file: %d %s", w.Code, w.Body.String())
	}
	if w := upload(t, h, "good.txt"); w.Code != http.StatusOK {
		t.Fatalf("next file after the panic: %d %s", w.Code, w.Body.String())
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/health", nil))
	var health map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &health)
	if health["failed"] != float64(1) || health["served"] != float64(1) || health["busy"] != float64(0) ||
		health["pid"] != float64(os.Getpid()) {
		t.Fatalf("health counters: %v", health)
	}
}

func TestConvertEmptyFileAlwaysIncludesMarkdownKey(t *testing.T) {
	eng := &readerEngine{empty: true}
	s := New(eng, 0)
	h := s.Handler()
	w := upload(t, h, "empty.txt")
	if w.Code != http.StatusOK {
		t.Fatalf("empty.txt: %d %s", w.Code, w.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	md, exists := raw["markdown"]
	if !exists || md != "" {
		t.Fatalf("expected explicit \"markdown\": \"\" key, got %v", raw)
	}
}

func TestConvertNoExtensionGivesClearError(t *testing.T) {
	eng := &readerEngine{}
	s := New(eng, 0)
	h := s.Handler()
	w := upload(t, h, "passwd")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no extension") {
		t.Fatalf("extensionless upload: %d %s", w.Code, w.Body.String())
	}
}

func TestServerIdleUnloadAndLazyReload(t *testing.T) {
	eng := &readerEngine{}
	s := New(eng, 0)
	s.SetIdleUnload(40 * time.Millisecond)
	defer s.cancelIdleTimer()
	h := s.Handler()

	if w := upload(t, h, "first.txt"); w.Code != http.StatusOK {
		t.Fatalf("first upload: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for eng.unloads.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if eng.unloads.Load() != 1 {
		t.Fatalf("unloads = %d, want 1 after idle", eng.unloads.Load())
	}
	if w := upload(t, h, "second.txt"); w.Code != http.StatusOK {
		t.Fatalf("second upload after idle unload: %d %s", w.Code, w.Body.String())
	}
	if eng.reloads.Load() != 1 {
		t.Fatalf("reloads = %d, want 1 on next /convert", eng.reloads.Load())
	}
}

// The last conversions often end together (a batch of files). Whichever ends last
// must arm the timer; a request of another kind that is still open must not
// prevent it.
func TestIdleUnloadAfterConversionsThatEndTogether(t *testing.T) {
	for i := range 20 {
		eng := &readerEngine{hold: make(chan struct{})}
		s := New(eng, 0)
		s.heavy, s.light = newLane(classHeavy, 2, 2), newLane(classLight, 4, 4)
		s.SetIdleUnload(20 * time.Millisecond)
		s.inflight.Add(1) // a long upload or a /settings request
		h := s.Handler()
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { upload(t, h, "a.txt") })
		}
		for deadline := time.Now().Add(10 * time.Second); eng.running.Load() < 4; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the conversions did not start")
			}
		}
		close(eng.hold)
		wg.Wait()
		for deadline := time.Now().Add(5 * time.Second); eng.unloads.Load() == 0; time.Sleep(2 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: the idle sessions were never unloaded", i)
			}
		}
	}
}
