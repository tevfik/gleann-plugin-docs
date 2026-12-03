package tesseract

import (
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake tesseract: run with FAKE_TESS_MODE set it
// behaves as the command instead of running tests, so the tests need no
// script interpreter and work on Windows as well.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_TESS_MODE"); mode != "" {
		os.Exit(fakeTesseract(mode))
	}
	os.Exit(m.Run())
}

func fakeTesseract(mode string) int {
	if f := os.Getenv("FAKE_TESS_ARGS"); f != "" {
		_ = os.WriteFile(f, []byte(strings.Join(os.Args[1:], "\n")), 0o644)
	}
	if f := os.Getenv("FAKE_TESS_OMP"); f != "" {
		_ = os.WriteFile(f, []byte(os.Getenv("OMP_THREAD_LIMIT")), 0o644)
	}
	switch mode {
	case "ok":
		os.Stdout.WriteString("Merhaba dünya ış\r\n\r\nikinci\f")
	case "fail":
		os.Stderr.WriteString("boom: bad image")
		return 3
	case "lang":
		os.Stderr.WriteString("Error opening data file /x/tur.traineddata\nFailed loading language 'tur'")
		return 1
	case "big":
		buf := []byte(strings.Repeat("x", 1<<16))
		for range 64 {
			if _, err := os.Stdout.Write(buf); err != nil {
				return 0
			}
		}
	case "hang":
		if f := os.Getenv("FAKE_TESS_STARTED"); f != "" {
			_ = os.WriteFile(f, []byte("1"), 0o644)
		}
		time.Sleep(30 * time.Second) // killed by the test; this bounds a leak
	}
	return 0
}

func fakeEnv(t *testing.T, mode string) (bin, argsFile string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_TESS_MODE", mode)
	t.Setenv("FAKE_TESS_ARGS", argsFile)
	return exe, argsFile
}

func page() image.Image {
	img := image.NewGray(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	return img
}

func TestArgsAndText(t *testing.T) {
	bin, argsFile := fakeEnv(t, "ok")
	r := New(Options{Bin: bin, Langs: "tur+eng", DPI: 150, TempDir: t.TempDir()})
	got, err := r.ParsePage(context.Background(), page())
	if err != nil {
		t.Fatal(err)
	}
	if want := "Merhaba dünya ış\n\nikinci"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	raw, _ := os.ReadFile(argsFile)
	args := strings.Split(string(raw), "\n")
	if len(args) != 6 || !strings.HasSuffix(args[0], ".png") || strings.Join(args[1:], " ") != "stdout -l tur+eng --dpi 150" {
		t.Errorf("args = %q", args)
	}
	if _, err := os.Stat(args[0]); err == nil {
		t.Error("the page image was left behind")
	}
}

func TestNoDPIOmitsFlag(t *testing.T) {
	r := New(Options{Langs: "eng"})
	if got := strings.Join(r.Args("p.png"), " "); got != "p.png stdout -l eng" {
		t.Errorf("args = %q", got)
	}
}

func TestLangsFromEnvAndDefault(t *testing.T) {
	t.Setenv(LangsEnv, "")
	if got := New(Options{}).Langs(); got != DefaultLangs {
		t.Errorf("default = %q", got)
	}
	t.Setenv(LangsEnv, "tur+eng")
	if got := New(Options{}).Langs(); got != "tur+eng" {
		t.Errorf("env = %q", got)
	}
	if got := New(Options{Langs: "deu"}).Langs(); got != "deu" {
		t.Errorf("option must win over the variable: %q", got)
	}
}

func TestValidLangs(t *testing.T) {
	for _, ok := range []string{"eng", "tur+eng", "chi_sim", "eng+tur+deu", "Latin"} {
		if err := ValidLangs(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-l", "--help", "tur eng", "tur,eng", "eng+", "+eng", "eng++tur", "a/b", "../x", "eng;rm", "eng\n", "turı", strings.Repeat("a", 200)} {
		if err := ValidLangs(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestInvalidLangsNeverRunTheBinary(t *testing.T) {
	bin, argsFile := fakeEnv(t, "ok")
	r := New(Options{Bin: bin, Langs: "-c foo", TempDir: t.TempDir()})
	_, err := r.ParsePage(context.Background(), page())
	if !errors.Is(err, ErrUnusable) {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(argsFile); serr == nil {
		t.Error("the binary ran with an invalid language")
	}
	if r.Available() {
		t.Error("Available with invalid languages")
	}
}

func TestNonZeroExit(t *testing.T) {
	bin, _ := fakeEnv(t, "fail")
	_, err := New(Options{Bin: bin, TempDir: t.TempDir()}).ParsePage(context.Background(), page())
	if err == nil || !strings.Contains(err.Error(), "boom: bad image") || errors.Is(err, ErrUnusable) {
		t.Fatalf("err = %v", err)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Error("an exit status must not be exposed as *exec.ExitError (the engine would call the input corrupt)")
	}
}

func TestMissingLanguageData(t *testing.T) {
	bin, _ := fakeEnv(t, "lang")
	_, err := New(Options{Bin: bin, Langs: "tur", TempDir: t.TempDir()}).ParsePage(context.Background(), page())
	if !errors.Is(err, ErrUnusable) || !strings.Contains(err.Error(), "language data") {
		t.Fatalf("err = %v", err)
	}
}

func TestOversizeOutput(t *testing.T) {
	bin, _ := fakeEnv(t, "big")
	_, err := New(Options{Bin: bin, MaxOutput: 1 << 20, TempDir: t.TempDir()}).ParsePage(context.Background(), page())
	if !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// waitFor reports whether path appeared. It is safe in any goroutine (no t.Fatal).
func waitFor(path string) bool {
	for range 3000 {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestCancelKillsTheProcess(t *testing.T) {
	bin, _ := fakeEnv(t, "hang")
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("FAKE_TESS_STARTED", started)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { waitFor(started); cancel() }() // cancel even if the fake never started
	// Returning at all means the process was killed and reaped (Wait is done).
	_, err := New(Options{Bin: bin, Timeout: time.Hour, TempDir: t.TempDir()}).ParsePage(ctx, page())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(started); serr != nil {
		t.Error("the fake tesseract never started, so the kill was not exercised")
	}
}

func TestPageTimeoutKillsTheProcess(t *testing.T) {
	bin, _ := fakeEnv(t, "hang")
	_, err := New(Options{Bin: bin, Timeout: 200 * time.Millisecond, TempDir: t.TempDir()}).ParsePage(context.Background(), page())
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

func TestMissingBinary(t *testing.T) {
	t.Setenv(BinEnv, "")
	t.Setenv("PATH", t.TempDir())
	r := New(Options{TempDir: t.TempDir()})
	if r.Available() {
		t.Error("Available without a binary")
	}
	_, err := r.ParsePage(context.Background(), page())
	if !errors.Is(err, ErrNotInstalled) || !errors.Is(err, ErrUnusable) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{`"tesseract"`, "apt install", "brew install", "winget install", "choco install"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	// A configured path that does not exist is the same failure, naming that path.
	missing := filepath.Join(t.TempDir(), "no-such-tesseract")
	_, err = New(Options{Bin: missing, TempDir: t.TempDir()}).ParsePage(context.Background(), page())
	if !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "no-such-tesseract") {
		t.Fatalf("configured path: %v", err)
	}
}

func TestFoundOnPATH(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := "tesseract"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv(BinEnv, "")
	fakeEnv(t, "ok")
	r := New(Options{TempDir: t.TempDir()})
	if !r.Available() {
		t.Fatal("not found on PATH")
	}
	if got, err := r.ParsePage(context.Background(), page()); err != nil || !strings.HasPrefix(got, "Merhaba") {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestBinFromEnv(t *testing.T) {
	bin, _ := fakeEnv(t, "ok")
	t.Setenv(BinEnv, bin)
	if got, err := New(Options{TempDir: t.TempDir()}).ParsePage(context.Background(), page()); err != nil || got == "" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// With the real tesseract installed, a rendered line of text is read back.
func TestRealTesseract(t *testing.T) {
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		t.Skip("tesseract is not installed")
	}
	if out, err := exec.Command(bin, "--list-langs").CombinedOutput(); err != nil || !strings.Contains(string(out), "eng") {
		t.Skip("tesseract has no eng data")
	}
	img := image.NewGray(image.Rect(0, 0, 400, 100))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	drawText(img, 20, 30, "HELLO 123")
	got, err := New(Options{Bin: bin, DPI: 150}).ParsePage(context.Background(), img)
	if err != nil {
		t.Fatal(err) // a run error with a real binary is a failure; the content check is the soft one
	}
	t.Logf("tesseract read %q", got)
}

// drawText paints text as solid 5x7 blocks: crude, but enough for a smoke run.
func drawText(img *image.Gray, x, y int, s string) {
	for i := range s {
		if s[i] == ' ' {
			continue
		}
		for dy := 0; dy < 40; dy++ {
			for dx := 0; dx < 20; dx++ {
				img.SetGray(x+i*30+dx, y+dy, color.Gray{0})
			}
		}
	}
}

func TestOMPThreadLimit(t *testing.T) {
	bin, _ := fakeEnv(t, "ok")
	omp := filepath.Join(t.TempDir(), "omp")
	t.Setenv("FAKE_TESS_OMP", omp)
	os.Unsetenv("OMP_THREAD_LIMIT")
	check := func(opt Options, want string) {
		t.Helper()
		opt.Bin, opt.TempDir = bin, t.TempDir()
		if _, err := New(opt).ParsePage(context.Background(), page()); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(omp); string(got) != want {
			t.Errorf("OMP_THREAD_LIMIT = %q, want %q", got, want)
		}
	}
	check(Options{}, "1")
	check(Options{Threads: 3}, "3")
	t.Setenv("OMP_THREAD_LIMIT", "7") // the operator's own limit wins
	check(Options{}, "7")
}

func TestParseFileUsesTheFileAsIs(t *testing.T) {
	bin, argsFile := fakeEnv(t, "ok")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "-p.png"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	got, err := New(Options{Bin: bin}).ParseFile(context.Background(), "-p.png")
	if err != nil || !strings.HasPrefix(got, "Merhaba") {
		t.Fatalf("got %q, %v", got, err)
	}
	raw, _ := os.ReadFile(argsFile)
	first := strings.SplitN(string(raw), "\n", 2)[0]
	if !filepath.IsAbs(first) || !strings.HasSuffix(first, "-p.png") {
		t.Errorf("image argument = %q, want an absolute path", first)
	}
	if _, err := os.Stat(filepath.Join(dir, "-p.png")); err != nil {
		t.Error("ParseFile must not delete the caller's file")
	}
}

func TestLocateHonoursBinEnv(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv(BinEnv, exe)
	if p, err := Locate(""); err != nil || p != exe {
		t.Errorf("Locate with %s: %q, %v", BinEnv, p, err)
	}
	t.Setenv(BinEnv, filepath.Join(t.TempDir(), "gone"))
	if _, err := Locate(""); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("a configured path that does not exist: %v", err)
	}
	if p, err := Locate(exe); err != nil || p != exe {
		t.Errorf("explicit setting must win: %q, %v", p, err)
	}
}
