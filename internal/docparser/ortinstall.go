package docparser

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ORTVersion is the ONNX Runtime release `models download` installs. The Go
// binding (onnxruntime_go) only needs a runtime whose API level is at least its own.
const ORTVersion = "1.31.0"

// ORTURLEnv overrides where the ONNX Runtime package is fetched from: an
// http(s) URL or a local path (also file://) of microsoft.ml.onnxruntime.<ver>.nupkg.
// The SHA-256 pin still applies, so a mirror must serve the identical file.
const ORTURLEnv = "GLEANN_ORT_URL"

// The official package moved to NuGet when github.com/microsoft/onnxruntime
// started answering 404. One nupkg (MIT licensed, built by Microsoft) holds the
// runtime for every platform.
const ortNupkgURL = "https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime/" + ORTVersion + "/microsoft.ml.onnxruntime." + ORTVersion + ".nupkg"

// ortNupkgSHA256 is the SHA-256 of that nupkg, pinned at build time.
const ortNupkgSHA256 = "7e35fdb4f5adb62f01e60798e2e5ed05108f5fbbe1cca03fbcc37903cf7c5e3b"

const (
	ortMaxPackage = 512 << 20 // download size cap
	ortMaxEntry   = 256 << 20 // uncompressed size cap of the extracted library
)

// ortRelease names the library inside the nupkg and how it is installed.
type ortRelease struct {
	Entry string // library path inside the nupkg
	Name  string // installed file name
}

var ortReleases = map[string]ortRelease{
	"linux/arm64": {
		Entry: "runtimes/linux-arm64/native/libonnxruntime.so",
		Name:  "libonnxruntime.so." + ORTVersion,
	},
	"linux/amd64": {
		Entry: "runtimes/linux-x64/native/libonnxruntime.so",
		Name:  "libonnxruntime.so." + ORTVersion,
	},
	"darwin/arm64": {
		Entry: "runtimes/osx-arm64/native/libonnxruntime.dylib",
		Name:  "libonnxruntime." + ORTVersion + ".dylib",
	},
}

// ORTDownloadSupported reports whether a pinned runtime exists for this platform.
func ORTDownloadSupported() bool {
	_, ok := ortReleases[runtime.GOOS+"/"+runtime.GOARCH]
	return ok
}

// ORTLibDir is where InstallORT puts the runtime (~/.gleann/lib), a directory
// FindORTLibrary already searches.
func ORTLibDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "lib"
	}
	return filepath.Join(home, ".gleann", "lib")
}

// InstallORT downloads the pinned ONNX Runtime NuGet package (or the one named
// by $GLEANN_ORT_URL), checks its SHA-256 and installs the shared library for
// this platform into dir (ORTLibDir when empty). It returns the library path. An
// existing library found by FindORTLibrary is left alone: the function then does
// nothing and returns that path.
func InstallORT(ctx context.Context, dir string, progress func(string)) (string, error) {
	if p, err := FindORTLibrary(); err == nil {
		return p, nil
	}
	rel, ok := ortReleases[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return "", fmt.Errorf("no pinned ONNX Runtime for %s/%s: install it yourself and set %s", runtime.GOOS, runtime.GOARCH, LibEnv)
	}
	if dir == "" {
		dir = ORTLibDir()
	}
	src := ortNupkgURL
	if v := strings.TrimSpace(os.Getenv(ORTURLEnv)); v != "" {
		src = v
	}
	return installORT(ctx, defaultORTOpts(), src, ortNupkgSHA256, rel, dir, progress)
}

// ortOpts tunes one install; InstallORT uses defaultORTOpts.
type ortOpts struct {
	Client   *http.Client
	MaxEntry int64         // cap on the extracted library
	Attempts int           // download attempts for transient failures
	Delay    time.Duration // pause before attempt n is n*Delay
}

func defaultORTOpts() ortOpts {
	return ortOpts{Client: http.DefaultClient, MaxEntry: ortMaxEntry, Attempts: 3, Delay: 2 * time.Second}
}

const (
	ortTempPrefix    = ".ort-"       // temp files of an install, never matched by the loader
	ortStaleAfter    = 1 * time.Hour // age after which a leftover temp file counts as abandoned
	ortProgressEvery = 16 << 20      // bytes between progress lines
)

// redactSource returns src fit for messages: for http(s) URLs the userinfo,
// query and fragment (tokens, presigned signatures) are dropped.
func redactSource(src string) string {
	u, err := url.Parse(src)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return src
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

// cleanORTTemp removes temp files an aborted install left in dir, including the
// libonnxruntime*.part files older versions wrote. Fresh files are kept: another
// process may be writing them.
func cleanORTTemp(dir string) {
	var all []string
	for _, g := range []string{ortTempPrefix + "*", "libonnxruntime*.part"} {
		m, _ := filepath.Glob(filepath.Join(dir, g))
		all = append(all, m...)
	}
	for _, f := range all {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > ortStaleAfter {
			os.Remove(f)
		}
	}
}

func installORT(ctx context.Context, o ortOpts, src, wantSHA string, rel ortRelease, dir string, progress func(string)) (string, error) {
	say := func(s string) {
		if progress != nil {
			progress(s)
		}
	}
	shown := redactSource(src)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	cleanORTTemp(dir)
	tmp, err := os.CreateTemp(dir, ortTempPrefix+"*.nupkg")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	say("fetching ONNX Runtime " + ORTVersion + " from " + shown)
	h := sha256.New()
	var n int64
	for attempt := 1; ; attempt++ {
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if err := tmp.Truncate(0); err != nil {
			return "", err
		}
		h.Reset()
		var transient bool
		n, transient, err = fetchORT(ctx, o.Client, src, io.MultiWriter(tmp, h), say)
		if err == nil {
			break
		}
		if !transient || attempt >= o.Attempts || ctx.Err() != nil {
			return "", fmt.Errorf("fetching ONNX Runtime from %s: %w (to use a mirror or a local copy of the nupkg set %s; to use your own runtime set %s)", shown, err, ORTURLEnv, LibEnv)
		}
		say(fmt.Sprintf("download failed (%v), retrying (%d/%d)", err, attempt, o.Attempts-1))
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt) * o.Delay):
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		return "", fmt.Errorf("%s: sha256 %s, expected %s", shown, got, wantSHA)
	}

	dest := filepath.Join(dir, rel.Name)
	if err := extractZipEntry(tmp, n, rel.Entry, dest, o.MaxEntry); err != nil {
		return "", err
	}
	// FindORTLibrary matches libonnxruntime.so / .dylib or a versioned file.
	// Linux also gets the soname link the old tarball had (.so -> .so.1 -> .so.<ver>).
	if strings.HasSuffix(rel.Name, ".dylib") {
		replaceSymlink(dir, "libonnxruntime.dylib", rel.Name)
	} else {
		replaceSymlink(dir, "libonnxruntime.so.1", rel.Name)
		replaceSymlink(dir, "libonnxruntime.so", "libonnxruntime.so.1")
	}
	say("installed " + dest)
	return dest, nil
}

func replaceSymlink(dir, link, target string) {
	p := filepath.Join(dir, link)
	os.Remove(p)
	_ = os.Symlink(target, p)
}

// fetchORT copies src into w. transient reports a failure worth retrying:
// connection errors, 5xx and 429. Errors never carry the URL's credentials.
func fetchORT(ctx context.Context, client *http.Client, src string, w io.Writer, say func(string)) (n int64, transient bool, err error) {
	body, total, transient, err := openORTSource(ctx, client, src)
	if err != nil {
		return 0, transient, err
	}
	defer body.Close()
	pw := &progressWriter{w: w, total: total, say: say}
	n, err = io.Copy(pw, io.LimitReader(body, ortMaxPackage+1))
	if err != nil {
		return n, ctx.Err() == nil, err
	}
	if n > ortMaxPackage {
		return n, false, fmt.Errorf("package larger than %d bytes", int64(ortMaxPackage))
	}
	return n, false, nil
}

type progressWriter struct {
	w     io.Writer
	total int64
	done  int64
	next  int64
	say   func(string)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.done >= p.next+ortProgressEvery {
		p.next = p.done
		if p.total > 0 {
			p.say(fmt.Sprintf("  %d of %d MB", p.done>>20, p.total>>20))
		} else {
			p.say(fmt.Sprintf("  %d MB", p.done>>20))
		}
	}
	return n, err
}

// fileURLPath turns a file:// URL into a filesystem path: percent-escapes are
// decoded, a Windows drive (file:///C:/x) loses its leading slash, and a host
// other than localhost becomes a UNC path.
func fileURLPath(u *url.URL) (string, error) {
	p := u.Path
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' && (p[1]|0x20) >= 'a' && (p[1]|0x20) <= 'z' {
		p = p[1:]
	}
	if u.Host != "" && u.Host != "localhost" {
		return `\\` + u.Host + filepath.FromSlash(p), nil
	}
	if p == "" {
		return "", errors.New("empty file URL path")
	}
	return filepath.FromSlash(p), nil
}

// openORTSource opens src: an http(s) URL, a file:// URL or a local path
// (including Windows paths such as C:\dir\x.nupkg). total is the size when known.
func openORTSource(ctx context.Context, client *http.Client, src string) (rc io.ReadCloser, total int64, transient bool, err error) {
	u, perr := url.Parse(src)
	switch {
	case perr == nil && (u.Scheme == "http" || u.Scheme == "https"):
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, 0, false, errors.New("invalid URL")
		}
		resp, err := client.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err // url.Error would repeat the URL, query included
			}
			return nil, 0, ctx.Err() == nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, 0, resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests, errors.New(resp.Status)
		}
		return resp.Body, resp.ContentLength, false, nil
	case perr == nil && u.Scheme == "file":
		p, err := fileURLPath(u)
		if err != nil {
			return nil, 0, false, err
		}
		src = p
	}
	f, err := os.Open(src)
	if err != nil {
		return nil, 0, false, err
	}
	if fi, err := f.Stat(); err == nil {
		total = fi.Size()
	}
	return f, total, false, nil
}

// unsafeZipName reports a name that could escape a directory when extracted.
func unsafeZipName(name string) bool {
	if strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, ":") {
		return true
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// extractZipEntry writes the entry `name` of a zip to dest atomically. Only that
// one entry is read and it goes to the caller's fixed path, never to a path from
// the archive; an archive with an unsafe entry name is refused outright. The
// entry may not exceed maxEntry bytes, whatever its header claims.
func extractZipEntry(r io.ReaderAt, size int64, name, dest string, maxEntry int64) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("reading the ONNX Runtime package: %w", err)
	}
	var found *zip.File
	for _, f := range zr.File {
		if unsafeZipName(f.Name) {
			return fmt.Errorf("refusing package: unsafe entry name %q", f.Name)
		}
		if f.Name == name && !f.FileInfo().IsDir() {
			found = f
		}
	}
	if found == nil {
		return fmt.Errorf("%s not found in the ONNX Runtime package (platform not shipped?)", name)
	}
	if found.UncompressedSize64 > uint64(maxEntry) {
		return fmt.Errorf("%s: entry is %d bytes, over the %d limit", name, found.UncompressedSize64, maxEntry)
	}
	rc, err := found.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	// A unique dot-file in the same directory: the loader's globs never match
	// it and concurrent installs do not share it.
	f, err := os.CreateTemp(filepath.Dir(dest), ortTempPrefix+"lib-*.tmp")
	if err != nil {
		return err
	}
	part := f.Name()
	if err := f.Chmod(0o755); err != nil {
		f.Close()
		os.Remove(part)
		return err
	}
	n, err := io.Copy(f, io.LimitReader(rc, maxEntry+1))
	if err == nil && n > maxEntry {
		err = fmt.Errorf("%s: entry larger than %d bytes", name, maxEntry)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, dest)
}
