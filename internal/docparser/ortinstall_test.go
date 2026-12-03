package docparser

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type zipEntry struct {
	name string
	body []byte
}

func fakeNupkg(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(e.body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sumHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

const testEntry = "runtimes/linux-x64/native/libonnxruntime.so"

var testRel = ortRelease{Entry: testEntry, Name: "libonnxruntime.so.9.9.9"}

func testOpts(c *http.Client, maxEntry int64) ortOpts {
	return ortOpts{Client: c, MaxEntry: maxEntry, Attempts: 3}
}

func serve(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/ort.nupkg") {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestInstallORTExtractsLayout(t *testing.T) {
	lib := []byte("not really a shared object")
	pkg := fakeNupkg(t,
		zipEntry{"build/native/include/x.h", []byte("x")},
		zipEntry{"runtimes/linux-x64/native/libonnxruntime_providers_shared.so", []byte("p")},
		zipEntry{testEntry, lib})
	srv := serve(t, pkg)
	dir := t.TempDir()
	got, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL+"/ort.nupkg", sumHex(pkg), testRel, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(dir, testRel.Name) {
		t.Fatalf("path %s", got)
	}
	if b, _ := os.ReadFile(got); !bytes.Equal(b, lib) {
		t.Fatalf("installed %q", b)
	}
	for link, want := range map[string]string{"libonnxruntime.so.1": testRel.Name, "libonnxruntime.so": "libonnxruntime.so.1"} {
		if target, err := os.Readlink(filepath.Join(dir, link)); err != nil || target != want {
			t.Fatalf("%s -> %q %v", link, target, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("unexpected files: %v", entries)
	}
}

func TestInstallORTDylibLink(t *testing.T) {
	pkg := fakeNupkg(t, zipEntry{"runtimes/osx-arm64/native/libonnxruntime.dylib", []byte("d")})
	srv := serve(t, pkg)
	rel := ortRelease{Entry: "runtimes/osx-arm64/native/libonnxruntime.dylib", Name: "libonnxruntime.9.9.9.dylib"}
	dir := t.TempDir()
	if _, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL+"/ort.nupkg", sumHex(pkg), rel, dir, nil); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "libonnxruntime.dylib")); err != nil || target != rel.Name {
		t.Fatalf("link %q %v", target, err)
	}
}

func TestInstallORTChecksumMismatch(t *testing.T) {
	pkg := fakeNupkg(t, zipEntry{testEntry, []byte("x")})
	srv := serve(t, pkg)
	dir := t.TempDir()
	_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL+"/ort.nupkg", strings.Repeat("0", 64), testRel, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("expected a checksum error, got %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left files behind: %v", entries)
	}
}

func TestInstallORTZipSlip(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "lib")
	pkg := fakeNupkg(t, zipEntry{"../evil.so", []byte("evil")}, zipEntry{testEntry, []byte("ok")})
	srv := serve(t, pkg)
	_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL+"/ort.nupkg", sumHex(pkg), testRel, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected an unsafe-name error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "evil.so")); err == nil {
		t.Fatal("entry escaped the install directory")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left files behind: %v", entries)
	}
}

func TestInstallORTOversizedEntry(t *testing.T) {
	pkg := fakeNupkg(t, zipEntry{testEntry, bytes.Repeat([]byte("a"), 4096)})
	srv := serve(t, pkg)
	dir := t.TempDir()
	_, err := installORT(context.Background(), testOpts(srv.Client(), 1024), srv.URL+"/ort.nupkg", sumHex(pkg), testRel, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected a size error, got %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left files behind: %v", entries)
	}
}

func TestInstallORTMissingPlatformEntry(t *testing.T) {
	pkg := fakeNupkg(t, zipEntry{"runtimes/linux-arm64/native/libonnxruntime.so", []byte("x")})
	srv := serve(t, pkg)
	dir := t.TempDir()
	_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL+"/ort.nupkg", sumHex(pkg), testRel, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected a missing-entry error, got %v", err)
	}
}

func TestInstallORTDownloadErrorNamesURLAndOverride(t *testing.T) {
	srv := serve(t, nil)
	url := srv.URL + "/missing.nupkg"
	_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), url, strings.Repeat("0", 64), testRel, t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), url) || !strings.Contains(err.Error(), ORTURLEnv) {
		t.Fatalf("error should name the URL and %s: %v", ORTURLEnv, err)
	}
}

func TestInstallORTLocalFileOverride(t *testing.T) {
	lib := []byte("local")
	pkg := fakeNupkg(t, zipEntry{testEntry, lib})
	file := filepath.Join(t.TempDir(), "ort.nupkg")
	if err := os.WriteFile(file, pkg, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{file, "file://" + file} {
		dir := t.TempDir()
		got, err := installORT(context.Background(), testOpts(http.DefaultClient, 1<<20), src, sumHex(pkg), testRel, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(got); !bytes.Equal(b, lib) {
			t.Fatalf("installed %q", b)
		}
	}
	// the pin still applies to a local file
	if _, err := installORT(context.Background(), testOpts(http.DefaultClient, 1<<20), file, strings.Repeat("0", 64), testRel, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("expected a checksum error, got %v", err)
	}
}

// TestInstallORTEnvOverride goes through InstallORT: $GLEANN_ORT_URL replaces
// the NuGet URL, and the pinned hash still gates the install (a synthetic
// package cannot match it).
func TestInstallORTEnvOverride(t *testing.T) {
	if !ORTDownloadSupported() {
		t.Skip("no pinned runtime for this platform")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(LibEnv, "")
	if _, err := FindORTLibrary(); err == nil {
		t.Skip("a runtime is already installed; InstallORT would not download")
	}
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.Write(fakeNupkg(t, zipEntry{testEntry, []byte("x")}))
	}))
	defer srv.Close()
	t.Setenv(ORTURLEnv, srv.URL+"/mirror.nupkg")
	_, err := InstallORT(context.Background(), "", nil)
	if !hit {
		t.Fatalf("mirror not used: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("pinned hash must reject the synthetic package, got %v", err)
	}
}

// TestInstallORTLive downloads the real package from NuGet. Opt in with GLEANN_LIVE_ORT=1.
func TestInstallORTLive(t *testing.T) {
	if os.Getenv("GLEANN_LIVE_ORT") != "1" {
		t.Skip("set GLEANN_LIVE_ORT=1 to download the real ONNX Runtime package")
	}
	rel, ok := ortReleases[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		t.Skip("no pinned runtime for this platform")
	}
	dir := t.TempDir()
	src := ortNupkgURL
	if v := os.Getenv(ORTURLEnv); v != "" {
		src = v
	}
	got, err := installORT(context.Background(), testOpts(http.DefaultClient, ortMaxEntry), src, ortNupkgSHA256, rel, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(got); err != nil || fi.Size() < 1<<20 {
		t.Fatalf("installed library %v %v", fi, err)
	}
}

func TestORTTooOld(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "libonnxruntime.so.1.21.0")
	if err := os.WriteFile(old, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "libonnxruntime.so")
	if err := os.Symlink(old, link); err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		old:                                  true,
		link:                                 true, // judged by its target
		"/x/libonnxruntime.so.1.24.0":        false,
		"/x/libonnxruntime.so." + ORTVersion: false,
		"/x/libonnxruntime.1.20.1.dylib":     true,
		"/x/libonnxruntime.so":               false, // no version: trust it
		"/x/onnxruntime.dll":                 false,
	}
	for p, want := range cases {
		if got := ortTooOld(p); got != want {
			t.Errorf("ortTooOld(%s) = %v, want %v", p, got, want)
		}
	}
}

func TestFindORTLibrarySkipsTempFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(LibEnv, "")
	lib := filepath.Join(home, ".gleann", "lib")
	os.MkdirAll(lib, 0o755)
	part := filepath.Join(lib, "libonnxruntime.so."+ORTVersion+".part")
	os.WriteFile(part, make([]byte, 1000), 0o644)
	os.WriteFile(filepath.Join(lib, ".ort-lib-123.tmp"), nil, 0o644)
	if p, err := FindORTLibrary(); err == nil && strings.HasPrefix(p, lib) {
		t.Fatalf("picked a half-written file: %s", p)
	}
	for name, want := range map[string]bool{
		"libonnxruntime.so.1.31.0.part": true, ".ort-lib-1.tmp": true, "x.tmp": true,
		"libonnxruntime.so.1.31.0": false, "libonnxruntime.so": false,
	} {
		if got := ortTempName(filepath.Join(lib, name)); got != want {
			t.Errorf("ortTempName(%s)=%v", name, got)
		}
	}
}

func TestCleanORTTemp(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	mk := func(name string, mt time.Time) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("x"), 0o644)
		os.Chtimes(p, mt, mt)
		return p
	}
	staleA := mk(".ort-111.nupkg", old)
	staleB := mk(".ort-lib-222.tmp", old)
	staleC := mk("libonnxruntime.so.1.31.0.part", old)
	fresh := mk(".ort-333.nupkg", time.Now())
	keep := mk("libonnxruntime.so.1.31.0", old)
	cleanORTTemp(dir)
	for _, p := range []string{staleA, staleB, staleC} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("stale %s not removed", filepath.Base(p))
		}
	}
	for _, p := range []string{fresh, keep} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed", filepath.Base(p))
		}
	}
}

func TestInstallORTConcurrent(t *testing.T) {
	lib := bytes.Repeat([]byte("L"), 100000)
	pkg := fakeNupkg(t, zipEntry{testEntry, lib})
	srv := serve(t, pkg)
	dir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL+"/ort.nupkg", sumHex(pkg), testRel, dir, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, testRel.Name)); !bytes.Equal(b, lib) {
		t.Fatal("torn library")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("leftovers: %v", entries)
	}
}

func TestRedactSource(t *testing.T) {
	got := redactSource("https://user:tok3n@mirror.example/a/ort.nupkg?X-Amz-Signature=SECRET#frag")
	if got != "https://mirror.example/a/ort.nupkg" {
		t.Fatalf("got %q", got)
	}
	if redactSource(`C:\dir\ort.nupkg`) != `C:\dir\ort.nupkg` {
		t.Fatal("path changed")
	}
}

func TestInstallORTNeverPrintsCredentials(t *testing.T) {
	srv := serve(t, nil)
	u := strings.Replace(srv.URL, "http://", "http://bob:hunter2@", 1) + "/missing.nupkg?sig=SECRET"
	var lines []string
	_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), u, strings.Repeat("0", 64), testRel, t.TempDir(), func(s string) { lines = append(lines, s) })
	all := strings.Join(lines, "\n") + "\n" + err.Error()
	for _, bad := range []string{"bob", "hunter2", "SECRET"} {
		if strings.Contains(all, bad) {
			t.Fatalf("%q leaked: %s", bad, all)
		}
	}
	// connection failure: url.Error would repeat the full URL
	srv.Close()
	_, err = installORT(context.Background(), testOpts(srv.Client(), 1<<20), u, strings.Repeat("0", 64), testRel, t.TempDir(), nil)
	for _, bad := range []string{"bob", "hunter2", "SECRET"} {
		if err == nil || strings.Contains(err.Error(), bad) {
			t.Fatalf("%q leaked: %v", bad, err)
		}
	}
}

func TestInstallORTCancelRemovesTempFile(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("z"), 1<<20))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	dir := t.TempDir()
	_, err := installORT(ctx, testOpts(srv.Client(), 1<<20), srv.URL, strings.Repeat("0", 64), testRel, dir, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestInstallORTRetries(t *testing.T) {
	pkg := fakeNupkg(t, zipEntry{testEntry, []byte("ok")})
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) <= 2 {
				http.Error(w, "busy", code)
				return
			}
			w.Write(pkg)
		}))
		dir := t.TempDir()
		if _, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL, sumHex(pkg), testRel, dir, nil); err != nil {
			t.Fatalf("%d: %v", code, err)
		}
		if calls.Load() != 3 {
			t.Fatalf("%d: %d calls", code, calls.Load())
		}
		srv.Close()
	}
	// bounded: always failing stops after Attempts; 404 is not retried
	for code, want := range map[int]int32{http.StatusBadGateway: 3, http.StatusNotFound: 1} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, "no", code)
		}))
		_, err := installORT(context.Background(), testOpts(srv.Client(), 1<<20), srv.URL, sumHex(pkg), testRel, t.TempDir(), nil)
		srv.Close()
		if err == nil || calls.Load() != want {
			t.Fatalf("%d: calls=%d err=%v", code, calls.Load(), err)
		}
	}
}

func TestProgressWriter(t *testing.T) {
	var lines []string
	pw := &progressWriter{w: io.Discard, total: 40 << 20, say: func(s string) { lines = append(lines, s) }}
	chunk := make([]byte, 1<<20)
	for i := 0; i < 40; i++ {
		pw.Write(chunk)
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "16 of 40 MB") {
		t.Fatalf("progress %q", lines)
	}
}

func TestFileURLPath(t *testing.T) {
	cases := map[string]string{
		"file:///tmp/my%20dir/x.nupkg": filepath.FromSlash("/tmp/my dir/x.nupkg"),
		"file://localhost/tmp/x.nupkg": filepath.FromSlash("/tmp/x.nupkg"),
		"file:///C:/Users/me/x.nupkg":  filepath.FromSlash("C:/Users/me/x.nupkg"),
		"file://server/share/x.nupkg":  `\\server` + filepath.FromSlash("/share/x.nupkg"),
	}
	for in, want := range cases {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := fileURLPath(u); err != nil || got != want {
			t.Errorf("%s -> %q %v, want %q", in, got, err, want)
		}
	}
}

func TestInstallORTFileURLWithEscapes(t *testing.T) {
	pkg := fakeNupkg(t, zipEntry{testEntry, []byte("esc")})
	d := filepath.Join(t.TempDir(), "my dir")
	os.MkdirAll(d, 0o755)
	f := filepath.Join(d, "ort.nupkg")
	os.WriteFile(f, pkg, 0o644)
	u := (&url.URL{Scheme: "file", Path: f}).String() // percent-encodes the space
	if _, err := installORT(context.Background(), testOpts(http.DefaultClient, 1<<20), u, sumHex(pkg), testRel, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
}
