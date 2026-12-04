package docparser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/oip"
)

// A server that drops packets: a probe waits for its whole timeout. After the outage is seen in a conversation the
// rest of it does not probe again for each page (the next conversation probes once more), so a document of many
// pages costs one probe timeout, not one per page.
func TestBlackholedServerCostsOneProbePerConversation(t *testing.T) {
	var probes atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/health/ready") {
			probes.Add(1)
		}
		select { // never answers
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { once.Do(func() { close(release) }); srv.Close() })
	r, err := NewRemote(RemoteConfig{Client: fastClient(t, srv.URL), Layout: "layout_publaynet", Det: "ppocrv5_mobile_det", Rec: "ppocrv5_latin_rec"})
	if err != nil {
		t.Fatal(err)
	}
	// Every reading of the clock is 6 s later than the last: the 5 s rule alone would probe at every page.
	var mu sync.Mutex
	clock := time.Now()
	r.now = func() time.Time { mu.Lock(); defer mu.Unlock(); clock = clock.Add(6 * time.Second); return clock }
	r.markDown(oip.Unavailable("timeout", "the call took too long")) // the outage seen by the first page

	call := func(ctx context.Context) error {
		_, err := r.Infer(ctx, StageDet, func(StageNames) []oip.Tensor { return nil }, func(StageNames) []oip.OutputSpec { return nil })
		return err
	}
	ctx := WithConversation(context.Background())
	start := time.Now()
	for page := 1; page <= 4; page++ {
		if err := call(ctx); !errorsIsUnavailable(err) {
			t.Fatalf("page %d: %v, want an outage", page, err)
		}
	}
	if n := probes.Load(); n != 1 {
		t.Errorf("%d probes for a conversation of 4 pages, want 1", n)
	}
	if d := time.Since(start); d > probeTimeout+3*time.Second {
		t.Errorf("4 pages took %v: more than one probe timeout (%v)", d, probeTimeout)
	}
	// The next conversation probes again.
	if err := call(WithConversation(context.Background())); !errorsIsUnavailable(err) {
		t.Fatal(err)
	}
	if n := probes.Load(); n != 2 {
		t.Errorf("%d probes after a second conversation, want 2", n)
	}
}

func errorsIsUnavailable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unavailable")
}

// fakeRunner stands for an ONNX session: using it after Close is the bug the unload must never cause.
type fakeRunner struct {
	closed atomic.Bool
	using  atomic.Int32
	misuse *atomic.Int32
	closes *atomic.Int32
}

func (f *fakeRunner) Close() error {
	if f.using.Load() != 0 {
		f.misuse.Add(1) // closed under a running page
	}
	f.closed.Store(true)
	f.closes.Add(1)
	return nil
}

func (f *fakeRunner) run(pause time.Duration) {
	f.using.Add(1)
	defer f.using.Add(-1)
	if f.closed.Load() {
		f.misuse.Add(1) // used after it was closed
	}
	time.Sleep(pause)
}

// An idle fallback model is closed after the idle period and opened again by the next use; one that a page is
// running on is never closed under it, by the idle timer or by close.
func TestLazyRunnerUnloadsWhenIdleAndNeverUnderAPage(t *testing.T) {
	var opens, closes, misuse atomic.Int32
	l := &lazyRunner[*fakeRunner]{open: func() (*fakeRunner, error) {
		opens.Add(1)
		return &fakeRunner{misuse: &misuse, closes: &closes}, nil
	}}
	idle := 20 * time.Millisecond
	v, release, err := l.acquire(idle)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * idle) // in use: the timer is not even set
	if closes.Load() != 0 || !l.loaded() {
		t.Fatalf("closed while in use (closes %d)", closes.Load())
	}
	v.run(0)
	release()
	release() // a second release is harmless
	deadline := time.Now().Add(5 * time.Second)
	for l.loaded() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if l.loaded() || closes.Load() != 1 {
		t.Fatalf("not unloaded after the idle period (loaded %v, closes %d)", l.loaded(), closes.Load())
	}
	// Used again: opened again. Many pages at once, each shorter than the idle period or not, while the timer fires.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				v, release, err := l.acquire(time.Millisecond)
				if err != nil {
					return
				}
				v.run(time.Duration(i%4) * time.Millisecond)
				release()
				time.Sleep(time.Duration((g+i)%3) * time.Millisecond)
			}
		}(g)
	}
	wg.Wait()
	if misuse.Load() != 0 {
		t.Fatalf("%d uses after a close or closes under a page", misuse.Load())
	}
	if opens.Load() < 2 {
		t.Errorf("opened %d times, want a reopening after the unload", opens.Load())
	}
	// Close while a page runs: the page keeps its model, the last release closes it, and nothing opens again.
	v, release, err = l.acquire(idle)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.close()
	if v.closed.Load() {
		t.Fatal("close shut the model under a running page")
	}
	v.run(0)
	release()
	if !v.closed.Load() || l.loaded() {
		t.Error("the last release did not close the model after close")
	}
	if _, _, err := l.acquire(idle); err == nil {
		t.Error("opened again after close")
	}
	if misuse.Load() != 0 {
		t.Fatalf("misuse %d", misuse.Load())
	}
}
