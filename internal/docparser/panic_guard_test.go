package docparser

import (
	"strings"
	"sync"
	"testing"
)

func TestRecoverIntoWorker(t *testing.T) {
	var err error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer RecoverInto(&err)
		var s []int
		_ = s[3] // index out of range
	}()
	wg.Wait()
	if err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("err = %v", err)
	}
}
