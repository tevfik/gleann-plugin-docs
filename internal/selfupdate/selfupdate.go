// Package selfupdate replaces the running plugin binary with the latest
// GitHub release of the same repository.
package selfupdate

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// APIBase is the GitHub REST root. GLEANN_GITHUB_API overrides it (mirror,
// GitHub Enterprise, tests).
func APIBase() string {
	if v := os.Getenv("GLEANN_GITHUB_API"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://api.github.com"
}

type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

type Release struct {
	Tag    string  `json:"tag_name"`
	Assets []Asset `json:"assets"`
}

// Upper limits for what a release may send; the archive is about 20 MB.
var (
	maxArchive = int64(256 << 20)
	maxSums    = int64(1 << 20)
)

var client = &http.Client{Timeout: 10 * time.Minute}

func get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return resp, nil
}

// Latest returns the latest published release of owner/repo.
func Latest(ctx context.Context, owner, repo string) (*Release, error) {
	resp, err := get(ctx, fmt.Sprintf("%s/repos/%s/%s/releases/latest", APIBase(), owner, repo))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var rel Release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	if rel.Tag == "" {
		return nil, fmt.Errorf("release of %s/%s has no tag", owner, repo)
	}
	return &rel, nil
}

var versionRe = regexp.MustCompile(`v?(\d+)\.(\d+)\.(\d+)`)

func parse(s string) (v [3]int, ok bool) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

// IsNewer reports whether latest is higher than current; ok is false when
// either has no MAJOR.MINOR.PATCH.
func IsNewer(current, latest string) (newer, ok bool) {
	c, okC := parse(current)
	l, okL := parse(latest)
	if !okC || !okL {
		return false, false
	}
	for i := range c {
		if c[i] != l[i] {
			return l[i] > c[i], true
		}
	}
	return false, true
}

// pickAsset finds "<binary>-<os>-<arch>.tar.gz" (the names release.yml makes).
func pickAsset(rel *Release, binary string) (Asset, error) {
	want := fmt.Sprintf("%s-%s-%s.tar.gz", binary, runtime.GOOS, runtime.GOARCH)
	for _, a := range rel.Assets {
		if a.Name == want {
			return a, nil
		}
	}
	return Asset{}, fmt.Errorf("release %s has no build for %s/%s (%s)", rel.Tag, runtime.GOOS, runtime.GOARCH, want)
}

func expectedSum(ctx context.Context, rel *Release, asset string) (string, error) {
	for _, a := range rel.Assets {
		n := strings.ToLower(a.Name)
		if n != "checksums.txt" && n != "sha256sums" && n != "sha256sums.txt" {
			continue
		}
		resp, err := get(ctx, a.URL)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(io.LimitReader(resp.Body, maxSums))
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			if len(f) >= 2 && strings.TrimPrefix(f[1], "*") == asset {
				return strings.ToLower(f[0]), nil
			}
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("release %s publishes none for %s; not installing an unverified binary", rel.Tag, asset)
}

// Install downloads the release asset for this platform, verifies it against
// the published checksum and replaces dest with it. A release without a checksum
// for the asset is refused. The old file is restored on failure.
func Install(ctx context.Context, rel *Release, binary, dest string) error {
	asset, err := pickAsset(rel, binary)
	if err != nil {
		return err
	}
	want, err := expectedSum(ctx, rel, asset.Name)
	if err != nil {
		return fmt.Errorf("checksums: %w", err)
	}
	resp, err := get(ctx, asset.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArchive+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxArchive {
		return fmt.Errorf("%s is larger than %d MB", asset.Name, maxArchive>>20)
	}
	h := sha256.Sum256(data)
	if got := hex.EncodeToString(h[:]); got != want {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", asset.Name, got, want)
	}

	tmp := filepath.Join(filepath.Dir(dest), "."+filepath.Base(dest)+".new")
	defer os.Remove(tmp)
	if err := extract(data, binary, tmp); err != nil {
		return err
	}
	old := dest + ".old"
	_ = os.Remove(old)
	if err := os.Rename(dest, old); err != nil {
		return fmt.Errorf("move old binary aside: %w", err)
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Rename(old, dest)
		return fmt.Errorf("install new binary: %w", err)
	}
	_ = os.Remove(old)
	return nil
}

func extract(archive []byte, binary, dest string) error {
	gz, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("no %s executable in the archive", binary)
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || !strings.HasPrefix(filepath.Base(h.Name), binary) {
			continue
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
}
