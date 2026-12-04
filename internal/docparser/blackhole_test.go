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
