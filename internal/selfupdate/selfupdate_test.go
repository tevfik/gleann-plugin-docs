package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIsNewer(t *testing.T) {
	for _, c := range []struct {
		cur, latest string
		newer, ok   bool
	}{
		{"1.3.0", "v1.4.0", true, true},
		{"v1.4.0", "v1.4.0", false, true},
		{"1.10.0", "v1.9.0", false, true},
		{"dev", "v1.4.0", false, false},
	} {
		n, ok := IsNewer(c.cur, c.latest)
		if n != c.newer || ok != c.ok {
			t.Errorf("IsNewer(%q,%q)=%v,%v", c.cur, c.latest, n, ok)
		}
	}
}

func release(t *testing.T, content, sumOverride string) {
	t.Helper()
	bin := "gleann-plugin-docs"
	asset := fmt.Sprintf("%s-%s-%s.tar.gz", bin, runtime.GOOS, runtime.GOARCH)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	// The archive member carries the platform suffix, like release.yml's.
	tw.WriteHeader(&tar.Header{Name: bin + "-" + runtime.GOOS + "-" + runtime.GOARCH, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg})
	tw.Write([]byte(content))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	hash := hex.EncodeToString(sum[:])
	if sumOverride != "" {
		hash = sumOverride
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/repos/tevfik/"+bin+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v1.4.0","assets":[{"name":%q,"browser_download_url":%q},{"name":"checksums.txt","browser_download_url":%q}]}`,
			asset, srv.URL+"/a", srv.URL+"/c")
	})
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) { w.Write(buf.Bytes()) })
	mux.HandleFunc("/c", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "other" {
			fmt.Fprintf(w, "%s  another-file.tar.gz\n", hash)
			return
		}
		fmt.Fprintf(w, "%s  %s\n", hash, asset)
	})
	t.Setenv("GLEANN_GITHUB_API", srv.URL)
}

func TestInstallReplacesBinaryAfterChecksum(t *testing.T) {
	release(t, "NEW", "")
	dest := filepath.Join(t.TempDir(), "gleann-plugin-docs")
	os.WriteFile(dest, []byte("OLD"), 0o755)
	rel, err := Latest(context.Background(), "tevfik", "gleann-plugin-docs")
	if err != nil || rel.Tag != "v1.4.0" {
		t.Fatalf("latest: %v %v", rel, err)
	}
	if err := Install(context.Background(), rel, "gleann-plugin-docs", dest); err != nil {
		t.Fatalf("install: %v", err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "NEW" {
		t.Fatalf("dest = %q", b)
	}
}

func TestInstallKeepsOldBinaryOnChecksumMismatch(t *testing.T) {
	release(t, "NEW", strings.Repeat("0", 64))
	dir := t.TempDir()
	dest := filepath.Join(dir, "gleann-plugin-docs")
	os.WriteFile(dest, []byte("OLD"), 0o755)
	rel, _ := Latest(context.Background(), "tevfik", "gleann-plugin-docs")
	if err := Install(context.Background(), rel, "gleann-plugin-docs", dest); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "OLD" {
		t.Fatalf("dest = %q", b)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("leftover files: %v", es)
	}
}

func TestInstallRefusesWhatItCannotCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Release)
		limit  int64
		want   string
	}{
		"no checksum file": {func(r *Release) { r.Assets = r.Assets[:1] }, maxArchive, "unverified"},
		"asset not listed": {func(r *Release) { r.Assets[1].URL += "?other" }, maxArchive, "unverified"},
		"archive too big":  {func(*Release) {}, 10, "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			release(t, "NEW", "")
			defer func(n int64) { maxArchive = n }(maxArchive)
			maxArchive = tc.limit
			dest := filepath.Join(t.TempDir(), "gleann-plugin-docs")
			os.WriteFile(dest, []byte("OLD"), 0o755)
			rel, err := Latest(context.Background(), "tevfik", "gleann-plugin-docs")
			if err != nil {
				t.Fatal(err)
			}
			tc.change(rel)
			if err := Install(context.Background(), rel, "gleann-plugin-docs", dest); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if b, _ := os.ReadFile(dest); string(b) != "OLD" {
				t.Errorf("dest = %q", b)
			}
		})
	}
}
