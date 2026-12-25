package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tevfik/gleann-plugin-docs/internal/config"
	"github.com/tevfik/gleann-plugin-docs/internal/engine"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/parser"
	"github.com/tevfik/gleann/modules/settings"
)

// PluginVersion is overridden at release build time with
// -ldflags "-X github.com/tevfik/gleann-plugin-docs/internal/httpserver.PluginVersion=<tag without v>".
var PluginVersion = "1.10.3"

const (
	PluginName = "gleann-plugin-docs"

	// TimeoutSec is the per-request HTTP timeout gleann applies to this plugin
	// (written to plugins.json). OCR of a scanned PDF takes about 1.7 s per page
	// on a 20-core ARM box, so gleann's default of 120 s cut off documents of
	// roughly 70 pages.
	TimeoutSec    = 900
	SchemaVersion = 2
)

var (
	Capabilities  = []string{"document-extraction"}
	SupportedExts = []string{
		".pdf", ".docx", ".doc", ".xlsx", ".xls",
		".pptx", ".ppt", ".epub", ".html", ".htm",
		".odt", ".ods", ".odp", ".rtf",
		".png", ".jpg", ".jpeg", ".tif", ".tiff", ".bmp", ".webp",
		".csv", ".txt", ".md",
	}
)

// Server implements the HTTP plugin server for gleann.
type Server struct {
	eng     engine.Converter
	port    int
	mu      sync.RWMutex
	httpSrv *http.Server
	stopped bool // Shutdown/Close ran: Serve must not start (or report an error)

	closeEng sync.Once
	engErr   error

	configErr string // what is wrong with the settings file (SetConfigError)

	token       string // --token / GLEANN_DOCS_TOKEN
	pluginToken string // GLEANN_PLUGIN_TOKEN, set by the gleann host that started this process

	maxMarkdown int64  // largest Markdown result returned (413 above)
	tempDir     string // per-instance temp directory, set by Serve

	// Admission control (P7): conversions are split into a heavy and a light
	// class (see lane.go). Each class runs at most its limit at once and lets
	// at most its queue bound more wait; further requests of that class are
	// refused with 429 + Retry-After instead of piling up until the host's
	// timeout. The GLEANN_DOCS_MAX_HEAVY / _MAX_LIGHT / _HEAVY_QUEUE /
	// _LIGHT_QUEUE settings configure the limits (queue 0: no waiting at all).
	heavy *lane
	light *lane

	baseCtx    context.Context // parent of every request context; cancelled to unblock handlers at the shutdown deadline
	cancelBase context.CancelFunc
	inflight   atomic.Int64 // /convert-style requests currently running
	converting atomic.Int64 // conversions running in the engine; the last one to end arms the idle timer

	uploadIdle time.Duration // no upload bytes for this long aborts the request (408)
	uploadMax  time.Duration // total upload time limit (408); the conversion phase is not covered

	drainCh   chan struct{} // closed when shutdown starts: waiters are refused, no new conversion starts
	drainOnce sync.Once

	// served / failed count the conversions since the start, for /health (the plugin may run as a service that
	// reads every upload, so a panic or a run of failures should be visible without its log).
	served, failed atomic.Int64

	// Idle unload: when idleUnload > 0, release OCR/VLM sessions after that
	// duration with no conversions running; reload on demand on the next /convert.
	engMu      sync.RWMutex
	idleMu     sync.Mutex
	idleUnload time.Duration
	idleTimer  *time.Timer
	unloaded   atomic.Bool
}

// IdleUnloader is optionally implemented by engines that can release ONNX/VLM
// sessions after an idle period and reload them on demand.
type IdleUnloader interface {
	UnloadIdle() bool
	EnsureReady()
}

// SetIdleUnload configures how long the server waits with no conversions in
// flight before releasing loaded OCR/VLM sessions (0 disables idle unloading).
func (s *Server) SetIdleUnload(d time.Duration) {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	s.idleUnload = d
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

func (s *Server) cancelIdleTimer() {
	s.idleMu.Lock()
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.idleMu.Unlock()
}

func (s *Server) armIdleTimer() {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	if s.idleUnload <= 0 || s.draining() {
		return
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	d := s.idleUnload
	s.idleTimer = time.AfterFunc(d, func() {
		u, ok := s.eng.(IdleUnloader)
		if !ok {
			return
		}
		s.engMu.Lock()
		defer s.engMu.Unlock()
		if s.converting.Load() > 0 {
			return // that conversion arms the timer again when it ends
		}
		if u.UnloadIdle() {
			s.unloaded.Store(true)
			log.Printf("[%s] idle for %s: unloaded OCR/VLM sessions to release memory", PluginName, d)
		}
	})
}

// drainGrace is how long Shutdown waits, after cancelling the request
// contexts, for handlers to return and remove their temporary files.
const drainGrace = 800 * time.Millisecond

// New creates a new HTTP plugin server.
// maxUploadBytes bounds the request body of /convert.
const maxUploadBytes = 256 << 20

// Admission defaults (P7). The host sends up to 16 files at once; half the
// CPUs (capped) run conversions while a bounded queue holds the rest.
const (
	defaultQueueBound    = 8
	defaultHeavyRunning  = 2   // OCR, VLM, LibreOffice and PDF/image work
	maxLightCap          = 8   // upper bound of the NumCPU default for light work
	defaultUploadIdleSec = 30  // GLEANN_DOCS_UPLOAD_IDLE_TIMEOUT, seconds
	defaultUploadMaxSec  = 600 // GLEANN_DOCS_UPLOAD_MAX_TIME, seconds
	readHeaderTimeout    = 15 * time.Second
	uploadHead           = 64 << 10 // upload bytes that must arrive before a request takes a ticket
	remoteRetryAfterMin  = 5        // Retry-After of a remote outage: the circuit re-probes every 5 s at most
	retryAfterMax        = 60       // Retry-After is clamped to 1..60 s
	durationSamples      = 16
)

// defaultLightRunning is NumCPU (GOMAXPROCS), at least 1, at most maxLightCap.
func defaultLightRunning() int {
	return min(max(runtime.GOMAXPROCS(0), 1), maxLightCap)
}

// envPositiveInt reads a positive integer setting; anything else keeps def.
func envPositiveInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// envNonNegInt reads a non-negative integer setting (0 is meaningful for the
// queue bound: no waiting); anything else keeps def.
func envNonNegInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v >= 0 {
		return v
	}
	return def
}

func New(eng engine.Converter, port int) *Server {
	if port <= 0 {
		port = 8765
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		eng:         eng,
		port:        port,
		token:       os.Getenv("GLEANN_DOCS_TOKEN"),
		pluginToken: os.Getenv("GLEANN_PLUGIN_TOKEN"),
		maxMarkdown: engine.MaxMarkdownBytes(),
		heavy: newLane(classHeavy, envPositiveInt("GLEANN_DOCS_MAX_HEAVY", defaultHeavyRunning),
			envNonNegInt("GLEANN_DOCS_HEAVY_QUEUE", defaultQueueBound)),
		light: newLane(classLight, envPositiveInt("GLEANN_DOCS_MAX_LIGHT", defaultLightRunning()),
			envNonNegInt("GLEANN_DOCS_LIGHT_QUEUE", defaultQueueBound)),
		baseCtx:    ctx,
		cancelBase: cancel,
		drainCh:    make(chan struct{}),
		uploadMax:  time.Duration(envPositiveInt("GLEANN_DOCS_UPLOAD_MAX_TIME", defaultUploadMaxSec)) * time.Second,
		uploadIdle: time.Duration(envPositiveInt("GLEANN_DOCS_UPLOAD_IDLE_TIMEOUT", defaultUploadIdleSec)) * time.Second,
	}
}

// SetToken sets the token that clients must present (the --token flag). It is
// accepted in addition to the GLEANN_PLUGIN_TOKEN of the gleann host.
func (s *Server) SetToken(token string) { s.token = token }

// SetConfigError makes /health show what is wrong with the settings file ("" =
// nothing). The text must hold no address or key: /health needs no token.
func (s *Server) SetConfigError(msg string) { s.configErr = msg }

// authRequired reports whether a bearer token is configured.
func (s *Server) authRequired() bool { return s.token != "" || s.pluginToken != "" }

// tokenPresented reports whether a token is configured and the request carries
// it. Settings that decide where document images go need this, not just a request that
// passes because no token is configured.
func (s *Server) tokenPresented(r *http.Request) bool { return s.authRequired() && s.authorized(r) }

// authorized reports whether the request carries one of the configured tokens
// as "Authorization: Bearer <token>". Every configured token is compared in
// constant time. Without a configured token everything is authorized.
func (s *Server) authorized(r *http.Request) bool {
	if !s.authRequired() {
		return true
	}
	scheme, got, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	gotSum := sha256.Sum256([]byte(strings.TrimSpace(got)))
	match := 0
	for _, want := range []string{s.token, s.pluginToken} {
		if want == "" {
			continue
		}
		wantSum := sha256.Sum256([]byte(want))
		match |= subtle.ConstantTimeCompare(gotSum[:], wantSum[:])
	}
	return match == 1
}

// guard protects every route: the request must be addressed to a loopback host
// (the server only listens on loopback, so anything else is a DNS-rebinding
// attempt), then, except for /health, carry the bearer token when one is
// configured. /health stays token-free because the gleann host probes it
// before it has a token to send; it only reports state. The guard also counts
// running requests so Shutdown can wait for them.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r) {
			writeError(w, http.StatusForbidden, "requests must be addressed to a loopback host")
			return
		}
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gleann-plugin-docs"`)
			writeError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
		if !s.authRequired() && fromForeignPage(r) {
			writeError(w, http.StatusForbidden, "requests from web pages of other sites are refused")
			return
		}
		s.inflight.Add(1)
		defer s.inflight.Add(-1)
		next.ServeHTTP(w, r)
	})
}

// fromForeignPage reports a request that changes state or starts work and that a
// web page of another site made the browser send. A form post to a loopback
// address needs no permission from us, so without a token any page the user
// opens could start conversions. Clients that are not browsers (the gleann host,
// curl) send neither header; pages served from this machine are accepted.
func fromForeignPage(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return false // only reports state, and the page cannot read the answer
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		return err != nil || !isLoopbackName(u.Hostname()) // "null" has no host
	}
	return strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site")
}

// Handler routes the plugin's endpoints.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/info", s.handleInfo)
	mux.HandleFunc("/convert", s.handleConvert)
	// Generic settings form for clients such as the gleann web UI. The server
	// listens on loopback only and PUT is preflighted by browsers; the Host
	// check keeps a DNS-rebound web page out too.
	mux.Handle("/settings", config.SettingsHandler(loopbackHost, s.tokenPresented))
	// Model downloads for the same clients; they outlive the request.
	mux.Handle("/models", config.Catalog().Handler(context.Background(), loopbackHost))
	return s.guard(mux)
}

// loopbackHost reports whether the request was addressed to this machine by a
// loopback name or address.
func loopbackHost(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return isLoopbackName(host)
}

func isLoopbackName(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Serve starts the HTTP server.
func (s *Server) Serve() error {
	addr := fmt.Sprintf("127.0.0.1:%d", s.port)

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Listen first: a successful bind proves no other instance owns this port,
	// so the per-port temp directory below can only hold leftovers of a
	// previous run that was killed.
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if tcp, ok := l.Addr().(*net.TCPAddr); ok {
		s.port = tcp.Port
	}
	s.prepareTemp()
	log.Printf("[%s] HTTP plugin listening on http://%s", PluginName, l.Addr())
	if !s.authRequired() {
		log.Printf("[%s] warning: no token configured (GLEANN_PLUGIN_TOKEN, --token); any local process can use this server", PluginName)
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		_ = l.Close()
		return nil
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		BaseContext:       func(net.Listener) context.Context { return s.baseCtx },
	}
	s.httpSrv = srv
	s.mu.Unlock()

	// A requested shutdown is not an error: ErrServerClosed means Shutdown or
	// Close ran, so the process can exit 0.
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// staleTempAge is how old a leftover of an earlier version must be before the
// startup sweep removes it from the system temp directory.
const staleTempAge = 2 * time.Hour

// prepareTemp empties this instance's temp directory, points the engine at it
// and removes old leftovers of earlier versions that used the system temp
// directory directly (only names this plugin creates, only when stale).
func (s *Server) prepareTemp() {
	dir := engine.InstanceTempDir(s.port)
	if err := engine.ResetTempDir(dir); err != nil {
		log.Printf("[%s] temp directory %s: %v (using the system temp directory)", PluginName, dir, err)
		return
	}
	s.tempDir = dir
	engine.SetTempDir(dir)
	if n := engine.SweepLegacyTemp(os.TempDir(), staleTempAge); n > 0 {
		log.Printf("[%s] removed %d stale temporary file(s) of earlier runs", PluginName, n)
	}
}

// Shutdown stops accepting requests, waits for running conversions to finish
// (so their temporary files are removed by the handlers) until ctx ends, then
// frees the engine. Serve returns nil once it has been called.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopped = true
	srv := s.httpSrv
	s.mu.Unlock()
	s.cancelIdleTimer()
	s.beginDrain()

	var err error
	if srv != nil {
		if err = srv.Shutdown(ctx); err != nil {
			// Deadline: cancel the running requests so their handlers return
			// and remove their temporary files, give them a moment, then drop
			// the remaining connections.
			s.cancelBase()
			s.waitIdle(drainGrace)
			_ = srv.Close()
		}
	}
	s.cancelBase()
	s.removeTemp()
	if cerr := s.closeEngine(); err == nil {
		err = cerr
	}
	return err
}

// beginDrain starts the drain: queued requests that have not begun are refused
// with 503 + Retry-After and no new conversion starts; running ones finish.
func (s *Server) beginDrain() { s.drainOnce.Do(func() { close(s.drainCh) }) }

func (s *Server) draining() bool {
	select {
	case <-s.drainCh:
		return true
	default:
		return false
	}
}

// writeUnavailable answers 503 with a Retry-After estimate: ln's when the
// request's class is known, the longer of both classes otherwise.
func (s *Server) writeUnavailable(w http.ResponseWriter, ln *lane, msg string) {
	if ln != nil {
		w.Header().Set("Retry-After", ln.retryAfter())
	} else {
		w.Header().Set("Retry-After", s.retryAfterAny())
	}
	writeError(w, http.StatusServiceUnavailable, msg)
}

var errDraining = errors.New("server is shutting down")

// waitIdle waits until no request is running, at most d.
func (s *Server) waitIdle(d time.Duration) {
	deadline := time.Now().Add(d)
	for s.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}

// removeTemp deletes this instance's temp directory.
func (s *Server) removeTemp() {
	if s.tempDir != "" {
		_ = os.RemoveAll(s.tempDir)
	}
}

// Close shuts down the HTTP server and frees engine resources.
func (s *Server) Close() error {
	s.mu.Lock()
	s.stopped = true
	srv := s.httpSrv
	s.mu.Unlock()
	s.cancelIdleTimer()
	s.beginDrain()

	s.cancelBase()
	if srv != nil {
		_ = srv.Close()
	}
	s.removeTemp()
	return s.closeEngine()
}

// closeEngine closes the engine exactly once (Shutdown and a deferred Close
// may both run).
func (s *Server) closeEngine() error {
	s.closeEng.Do(func() {
		if s.eng != nil {
			s.engErr = s.eng.Close()
		}
	})
	return s.engErr
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	backends := map[string]bool{}
	missing := []string{}
	switch eng := s.eng.(type) {
	case nil:
	case engine.BackendReporter:
		backends = eng.BackendStatus()
		missing = eng.MissingFormats()
	default:
		backends["docling-eif"] = eng.IsAvailable()
	}
	body := map[string]any{
		"status":          "ok",
		"ready":           s.eng != nil && !s.draining(),
		"plugin":          PluginName,
		"version":         PluginVersion,
		"schema_version":  SchemaVersion,
		"capabilities":    Capabilities,
		"timeout":         TimeoutSec,
		"max_concurrency": s.heavy.maxRunning + s.light.maxRunning,
		"concurrency":     map[string]any{classHeavy: s.heavy.status(), classLight: s.light.status()},
		"backends":        backends,
		"missing":         missing,
	}
	// Present only when a remote inference server is configured. /health needs
	// no token, so it carries the cached state and never the address, the key
	// or anything the server said.
	if rep, ok := s.eng.(engine.InferenceReporter); ok {
		if inf := rep.InferenceStatus(); inf != nil {
			body["inference"] = inf
			// The top-level status stays "ok" and the HTTP code 200: the plugin serves, and a host or monitor
			// that reads status=="ok" as "running" would flap. A stage that is not on its remote (accelerator)
			// path is flagged here and in inference.status/stage_state.
			if inf["status"] == "degraded" {
				body["degraded"] = true
			}
		}
	}
	if s.configErr != "" {
		body["config_error"] = s.configErr
	}
	body["pid"] = os.Getpid()
	body["busy"] = s.inflight.Load()
	body["served"] = s.served.Load()
	body["failed"] = s.failed.Load()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":           PluginName,
		"version":        PluginVersion,
		"schema_version": SchemaVersion,
		"capabilities":   Capabilities,
		"extensions":     SupportedExts,
		"settings":       map[string]any{"path": "/settings", "schema_version": settings.SchemaVersion},
	})
}

// PageMarksHeader is the request header by which gleann asks /convert for page marks: "1" starts each PDF page's text
// with the line "--- Page N ---" (parser.PageMark), from which gleann sets each passage's page.
const PageMarksHeader = "X-Gleann-Page-Marks"

func (s *Server) handleConvert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "only POST is supported")
		return
	}

	// The 256 MB argument of ParseMultipartForm is only the in-memory
	// threshold; the body itself is capped so an oversized upload is refused
	// instead of being spooled to disk and decoded (P-05).
	if s.eng == nil {
		s.writeUnavailable(w, nil, "engine is not configured")
		return
	}

	if s.draining() {
		s.writeUnavailable(w, nil, "server is shutting down")
		return
	}

	// Admission (P7): the upload's class is known from its extension, so the
	// ticket of that class is taken once the first uploadHead bytes of the
	// file are there. When running + waiting conversions of the class are at
	// the cap, spoolUpload refuses with 429 and that class's Retry-After.
	ln, tmpPath, filename, ok := s.spoolUpload(w, r)
	if ln != nil {
		defer ln.releaseTicket()
	}
	if !ok {
		return
	}
	defer os.Remove(tmpPath)

	// The upload is fully read (to EOF), so net/http now watches the
	// connection: a client that disconnects while queued cancels r.Context().
	if err := ln.acquire(r.Context(), s); err != nil {
		if errors.Is(err, errDraining) {
			s.writeUnavailable(w, ln, "server is shutting down")
		} else {
			s.writeUnavailable(w, ln, "conversion wait cancelled")
		}
		return
	}
	defer ln.release()

	s.converting.Add(1)
	defer func() {
		if s.converting.Add(-1) == 0 {
			s.armIdleTimer()
		}
	}()
	s.cancelIdleTimer()
	if u, ok := s.eng.(IdleUnloader); ok && s.unloaded.Load() {
		s.engMu.Lock()
		if s.unloaded.Load() {
			u.EnsureReady()
			s.unloaded.Store(false)
		}
		s.engMu.Unlock()
	}

	s.engMu.RLock()
	start := time.Now()
	ctx := r.Context()
	if r.Header.Get(PageMarksHeader) == "1" {
		ctx = engine.WithPageMarks(ctx) // a PDF's pages start with "--- Page N ---" (parser.PageMark)
	}
	markdown, pageCount, err := s.convert(ctx, tmpPath)
	s.engMu.RUnlock()
	if err != nil {
		s.failed.Add(1)
		if !errors.Is(err, context.Canceled) {
			ln.recordDuration(time.Since(start))
		}
		s.writeConvertError(w, ln, err)
		return
	}
	ln.recordDuration(time.Since(start))
	if int64(len(markdown)) > s.maxMarkdown {
		s.failed.Add(1)
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("converted text is %d bytes, over the %d byte limit (GLEANN_DOCS_MAX_MARKDOWN_BYTES)", len(markdown), s.maxMarkdown))
		return
	}

	s.served.Add(1)

	parse := parser.ParseDocument
	if engine.PageMarksWritten(ctx) {
		parse = parser.ParseMarkedDocument
	}
	parsed := parse(markdown, filename, parser.FormatOf(filename), pageCount)
	parsed.Backend = s.eng.BackendName()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(parsed)
}

// convert runs the engine on one file; a panic becomes this request's error (500, "internal error (panic)")
// instead of a dropped connection, and is logged with its stack.
func (s *Server) convert(ctx context.Context, path string) (md string, pages int, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[%s] %s: internal error (panic): %v\n%s", PluginName, filepath.Base(path), r, debug.Stack())
			md, pages, err = "", 0, fmt.Errorf("internal error (panic): %v", r)
		}
	}()
	return s.eng.Convert(ctx, path)
}

func isExtensionSupported(ext string) bool {
	for _, supported := range SupportedExts {
		if strings.EqualFold(supported, ext) {
			return true
		}
	}
	return false
}

// writeConvertError maps a conversion failure to a status code: a client that
// went away gets no body, a document that cannot be read (corrupt, or a page
// that no reader could read) 422, a missing or unavailable backend 503, an
// input over a limit 413, a deadline 504; a failure of this service (a VLM that
// cannot load, a full disk, a crashed child, a local model error) and anything
// else untyped is 500.
func (s *Server) writeConvertError(w http.ResponseWriter, ln *lane, err error) {
	msg := fmt.Sprintf("conversion failed: %v", err)
	switch {
	case errors.Is(err, context.Canceled):
		// The client is gone (or the server is shutting down): nobody reads a body.
		w.Header().Set("Retry-After", ln.retryAfter())
		w.WriteHeader(http.StatusServiceUnavailable)
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, msg)
	case errors.Is(err, engine.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, msg)
	case errors.Is(err, engine.ErrCorruptInput), errors.Is(err, engine.ErrPageUnreadable):
		writeError(w, http.StatusUnprocessableEntity, msg)
	case errors.Is(err, engine.ErrInternal):
		writeError(w, http.StatusInternalServerError, msg)
	case errors.Is(err, engine.ErrBackendUnavailable):
		if errors.Is(err, oip.ErrInferUnavailable) {
			// The remote server is probed again after 5 s at the earliest: a
			// retry before that meets the same closed circuit.
			n, _ := strconv.Atoi(ln.retryAfter())
			w.Header().Set("Retry-After", strconv.Itoa(max(n, remoteRetryAfterMin)))
			writeError(w, http.StatusServiceUnavailable, msg)
			break
		}
		s.writeUnavailable(w, ln, msg)
	default:
		writeError(w, http.StatusInternalServerError, msg)
	}
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	clean := maskPaths(msg)
	if clean != msg {
		log.Printf("[http] %d: %s", code, msg) // the full paths stay in the log
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": clean})
}

// Path patterns. A segment holds no separator, space or punctuation; a path
// may hold single spaces inside a segment ("My Documents", "Program Files"),
// and its last segment, when it has an extension, may too ("secret plan.pdf").
const (
	pathSeg   = `[^/\\\s:;,"'()<>|]+(?: [^/\\\s:;,"'()<>|]+)*`
	pathWord  = `[^/\\\s:;,"'()<>|]+`
	pathExt   = pathWord + `(?: ` + pathWord + `)*?\.[A-Za-z][A-Za-z0-9]{0,5}\b`
	pathStart = "(^|[\\s\"'(=\\[:<`])"
)

var (
	unixPathRe = regexp.MustCompile(pathStart + `((?:file://)?(?:~/|/)(?:` + pathSeg + `/)*(?:` + pathExt + `|` + pathWord + `))`)
	winPathRe  = regexp.MustCompile(pathStart + `([A-Za-z]:[\\/](?:(?:` + pathSeg + `[\\/])+(?:` + pathExt + `|` + pathWord + `)|` + pathExt + `))`)
	uncPathRe  = regexp.MustCompile(pathStart + `(\\\\` + pathWord + `(?:\\` + pathSeg + `)+)`)
	extRe      = regexp.MustCompile(`\.[A-Za-z][A-Za-z0-9]{0,5}$`)
	// Roots that no API path of the inference server lives under.
	systemRoots = []string{"/home/", "/usr/", "/opt/", "/var/", "/tmp/", "/etc/", "/srv/", "/root/", "/Users/", "/mnt/",
		"/Volumes/", "/private/", "/lib/", "/bin/", "/snap/", "/nix/", "/proc/", "/dev/", "/run/", "/data/", "/media/", "/Library/", "/Applications/"}
)

// maskPaths removes server file system paths from an error message: where the
// upload, the models, the runtime library or a tool live is the server's
// business and must not reach the client or the end user behind it. Temporary
// directories are masked first, then every absolute path is cut to its file
// name: Unix paths under a system root or with a file extension, "~/", "file://"
// and Windows drive and UNC paths. URL paths of the inference server
// ("POST /v2/models/x/infer", "/v2/models/det/versions/1.2") and text such as "a:\d+" stay as they are.
func maskPaths(msg string) string {
	msg = maskTempPaths(msg)
	base := func(p string) string {
		if i := strings.LastIndexAny(p, `/\`); i >= 0 {
			p = p[i+1:]
		}
		return p
	}
	repl := func(re *regexp.Regexp, keep func(string) bool) {
		msg = re.ReplaceAllStringFunc(msg, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if !keep(sub[2]) {
				return m
			}
			return sub[1] + base(sub[2])
		})
	}
	repl(winPathRe, func(string) bool { return true })
	repl(uncPathRe, func(string) bool { return true })
	repl(unixPathRe, func(p string) bool {
		if strings.HasPrefix(p, "file://") || strings.HasPrefix(p, "~/") || extRe.MatchString(p) {
			return true
		}
		for _, r := range systemRoots {
			if strings.HasPrefix(p, r) {
				return true
			}
		}
		return false
	})
	return msg
}

// maskTempPaths removes temporary-directory prefixes from an error message:
// where the upload lives on the server's file system is an implementation
// detail and must not reach the client (anydoc and os errors embed the full
// path). Every error response goes through here, so no route can leak one.
func maskTempPaths(msg string) string {
	dirs := []string{engine.TempDir(), os.TempDir()}
	// Longest first: the instance dir lives under the system temp dir.
	if len(dirs[0]) < len(dirs[1]) {
		dirs[0], dirs[1] = dirs[1], dirs[0]
	}
	for _, dir := range dirs {
		if dir == "" || dir == string(filepath.Separator) {
			continue
		}
		msg = maskDir(msg, dir)
	}
	return msg
}

// maskDir replaces dir by "<temp>" where it stands on a path boundary: not in
// the middle of another path (/var/tmp is not /tmp) and not as the prefix of a
// longer name (/tmpfoo).
func maskDir(msg, dir string) string {
	isName := func(c byte) bool {
		return c == '_' || c == '-' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	var b strings.Builder
	for {
		i := strings.Index(msg, dir)
		if i < 0 {
			break
		}
		end := i + len(dir)
		before := i == 0 || !(isName(msg[i-1]) || msg[i-1] == '/' || msg[i-1] == '\\')
		after := end == len(msg) || !isName(msg[end])
		b.WriteString(msg[:i])
		if before && after {
			b.WriteString("<temp>")
		} else {
			b.WriteString(dir)
		}
		msg = msg[end:]
	}
	b.WriteString(msg)
	return b.String()
}

// idleBody refreshes the connection's read deadline before every read, so an
// upload is aborted when no byte arrives for idle, however slowly it
// otherwise flows. Without a deadline-capable writer (tests) it is a no-op.
type idleBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	idle  time.Duration
	final time.Time // absolute end of the upload phase
}

func (b *idleBody) Read(p []byte) (int, error) {
	d := time.Now().Add(b.idle)
	if d.After(b.final) {
		d = b.final
	}
	_ = b.rc.SetReadDeadline(d)
	return b.ReadCloser.Read(p)
}

// failWriter marks errors of the destination file so they are not mistaken
// for upload read errors.
type failWriter struct{ w io.Writer }

type writeFailure struct{ error }

func (f failWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err != nil {
		err = writeFailure{err}
	}
	return n, err
}

// spoolUpload streams the "file" part of the multipart body straight into one
// file in the per-user temp root (no second copy, nothing in the system temp
// directory), under the size cap and an idle read deadline. On success the
// caller owns (and removes) the file and the ticket of the returned lane
// (non-nil whenever a ticket is held, also on failure); on any failure the response is written
// and the file is already gone.
//
// The ticket is taken when the first uploadHead bytes of the file have arrived
// (or all of a smaller file), so connections that announce a file and send
// nothing cannot fill a class.
func (s *Server) spoolUpload(w http.ResponseWriter, r *http.Request) (ln *lane, tmpPath, filename string, ok bool) {
	rc := http.NewResponseController(w)
	r.Body = &idleBody{ReadCloser: http.MaxBytesReader(w, r.Body, maxUploadBytes), rc: rc, idle: s.uploadIdle, final: time.Now().Add(s.uploadMax)}
	// The deadline must not outlive the upload: net/http's connection watcher
	// (which detects a disconnect while queued) reads on the same connection.
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	fail := func(err error) {
		var tooBig *http.MaxBytesError
		var ne net.Error
		var wf writeFailure
		switch {
		case errors.As(err, &wf):
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("write temp file: %v", wf.error))
		case errors.As(err, &tooBig):
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds %d MB", maxUploadBytes>>20))
		case errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusRequestTimeout, fmt.Sprintf("upload timed out: no data for %v or over %v in total", s.uploadIdle, s.uploadMax))
		default:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("parse multipart: %v", err))
		}
	}

	mr, err := r.MultipartReader()
	if err != nil {
		fail(err)
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			writeError(w, 422, "missing 'file' field: http: no such file")
			return
		}
		if err != nil {
			fail(err)
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			continue // NextPart skips the unread rest of the part
		}
		filename = part.FileName()
		ext := strings.ToLower(filepath.Ext(filename))
		if ext == "" {
			writeError(w, http.StatusBadRequest, "the file name has no extension")
			return
		}
		if !isExtensionSupported(ext) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("Unsupported extension: %s", ext))
			return
		}
		class := s.classFor(ext)
		want := s.laneFor(class)
		busy := func() {
			w.Header().Set("Retry-After", want.retryAfter())
			writeError(w, http.StatusTooManyRequests, "too many "+class+" conversions in progress; retry after the indicated delay")
		}
		if want.full() {
			busy()
			return
		}
		head := make([]byte, uploadHead)
		n, err := io.ReadFull(part, head)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			fail(err)
			return
		}
		if !want.tryTicket() {
			busy()
			return
		}
		ln = want
		ln.uploading.Add(1)
		defer ln.uploading.Add(-1)
		tmpFile, err := os.CreateTemp(engine.TempDir(), "gleann_upload_*"+ext)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("create temp file: %v", err))
			return
		}
		tmpPath = tmpFile.Name()
		_, err = io.Copy(failWriter{tmpFile}, io.MultiReader(bytes.NewReader(head[:n]), part))
		if cerr := tmpFile.Close(); err == nil && cerr != nil {
			err = writeFailure{cerr}
		}
		if err == nil {
			// Read the rest of the body to EOF: net/http watches the
			// connection for a disconnect only after that.
			_, err = io.Copy(io.Discard, r.Body)
		}
		if err != nil {
			_ = os.Remove(tmpPath)
			fail(err)
			return
		}
		return ln, tmpPath, filename, true
	}
}
