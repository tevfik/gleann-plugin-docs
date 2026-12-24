package oip

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

var (
	// ErrInferUnavailable marks a failure that every later call is likely to hit
	// as well: the server is down or not ready, it refused the credential, it
	// redirected, a call timed out, or its models do not match what the caller
	// needs. Callers stop the whole job on it instead of skipping item after item.
	ErrInferUnavailable = errors.New("remote inference server unavailable")
	// ErrBadResponse marks a reply that does not match the request: wrong
	// shape, datatype, value count or not JSON. It concerns one call.
	ErrBadResponse = errors.New("unexpected inference response")
	// ErrResponseTooLarge marks a reply over the bound the request implies.
	ErrResponseTooLarge = errors.New("inference response exceeds its size bound")
)

// StatusError is a refusal by the server that concerns one call (a model
// error or a bad request), as opposed to ErrInferUnavailable.
type StatusError struct {
	Code int
	Msg  string // sanitised, at most 256 bytes
}

func (e *StatusError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("inference server answered HTTP %d", e.Code)
	}
	return fmt.Sprintf("inference server answered HTTP %d: %s", e.Code, e.Msg)
}

// Defaults.
const (
	DefaultTimeout     = 60 * time.Second
	DefaultMaxInflight = 4
	DefaultMaxResponse = 256 << 20
	maxAttempts        = 3
	maxRetryAfter      = 5 * time.Second
	errBodyRead        = 4 << 10
	errMsgMax          = 256
	jsonSlack          = 64 << 10 // headroom on top of the computed response bound
	jsonBytesPerValue  = 32       // generous text size of one float, nested arrays included
	metadataMax        = 1 << 20
)

// Options configure a Client.
type Options struct {
	BaseURL string
	// Token is sent as "Authorization: Bearer <token>", or as the value of
	// AuthHeader when that is set. It is never logged or put into an error.
	Token      string
	AuthHeader string
	// AllowPlaintext permits http:// to a host that is not this machine when a
	// token is set (the token and the page images then cross the network in clear).
	AllowPlaintext bool

	Timeout          time.Duration // per inference call, retries included (default 60 s)
	MaxInflight      int           // concurrent calls (default 4)
	MaxResponseBytes int64         // cap of the computed response bound (default 256 MiB)

	// Binary sends and asks for raw little-endian values after the JSON part (the
	// binary data extension of KServe's Open Inference Protocol as NVIDIA Triton
	// defines it) instead of numbers as text. Only for a server that supports it.
	Binary bool

	// RetryBase is the first backoff (default 200 ms; the second is four times it).
	RetryBase time.Duration
	// Transport replaces the HTTP transport (tests).
	Transport http.RoundTripper
	// Sleep replaces the backoff wait (tests).
	Sleep func(ctx context.Context, d time.Duration) error
}

// Client talks to one inference server. It is safe for concurrent use.
type Client struct {
	base     *url.URL
	hc       *http.Client
	token    string
	header   string
	timeout  time.Duration
	maxResp  int64
	retry    time.Duration
	binary   bool
	refused  atomic.Int32 // binary calls in a row that the server refused and then answered as JSON
	sem      chan struct{}
	sleep    func(context.Context, time.Duration) error
	now      func() time.Time
	jitterFn func(time.Duration) time.Duration
}

// New validates the options and builds a client. It does not contact the server.
func New(o Options) (*Client, error) {
	u, err := ParseBaseURL(o.BaseURL)
	if err != nil {
		return nil, err
	}
	if err := ValidAuthHeader(o.AuthHeader); err != nil {
		return nil, err
	}
	if strings.EqualFold(u.Scheme, "http") && o.Token != "" && !IsLoopback(u) && !o.AllowPlaintext {
		return nil, fmt.Errorf("refusing to send the token and page images in clear over http:// to %s; use https:// or allow plaintext explicitly", u.Host)
	}
	if strings.ContainsAny(o.Token, "\r\n\x00") {
		return nil, fmt.Errorf("the token contains a control character")
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.MaxInflight <= 0 {
		o.MaxInflight = DefaultMaxInflight
	}
	if o.MaxResponseBytes <= 0 {
		o.MaxResponseBytes = DefaultMaxResponse
	}
	if o.RetryBase <= 0 {
		o.RetryBase = 200 * time.Millisecond
	}
	rt := o.Transport
	if rt == nil {
		rt = &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 10 * time.Second,
			DisableCompression:  true, // traffic stays predictable; the size bound wraps the body as sent
			MaxConnsPerHost:     o.MaxInflight + 2,
			MaxIdleConnsPerHost: o.MaxInflight + 2,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	}
	c := &Client{
		base: u, token: o.Token, header: o.AuthHeader,
		timeout: o.Timeout, maxResp: o.MaxResponseBytes, retry: o.RetryBase, binary: o.Binary,
		sem:   make(chan struct{}, o.MaxInflight),
		sleep: o.Sleep, now: time.Now,
		jitterFn: func(d time.Duration) time.Duration { return d + rand.N(d/2+1) },
		hc: &http.Client{
			Transport: rt,
			// A redirect would resend the page image, and Go forwards custom
			// headers (a key) across hosts: never follow one.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if c.sleep == nil {
		c.sleep = sleepCtx
	}
	return c, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Host is host:port of the server, the only part of the address that is logged.
func (c *Client) Host() string { return c.base.Host }

// Binary reports whether tensors are sent as raw bytes.
func (c *Client) Binary() bool { return c.binary && !c.BinaryRefused() }

// BinaryRefused reports that Options.Binary is set but the server does not take
// it, so the client went over to JSON (see Infer).
func (c *Client) BinaryRefused() bool { return c.refused.Load() >= binaryRefusals }

// MaxInflight is the number of calls that may run at once.
func (c *Client) MaxInflight() int { return cap(c.sem) }

// Close drops idle connections.
func (c *Client) Close() {
	if t, ok := c.hc.Transport.(interface{ CloseIdleConnections() }); ok {
		t.CloseIdleConnections()
	}
}

// UnavailableError is an ErrInferUnavailable with a short category that is
// safe to show to anyone (Kind) and a longer message for the operator.
type UnavailableError struct {
	Kind string
	Msg  string
}

func (e *UnavailableError) Error() string { return ErrInferUnavailable.Error() + ": " + e.Msg }

// Is makes errors.Is(err, ErrInferUnavailable) true.
func (e *UnavailableError) Is(target error) bool { return target == ErrInferUnavailable }

// Unavailable builds an ErrInferUnavailable of the given category.
func Unavailable(kind, format string, args ...any) error {
	return &UnavailableError{Kind: kind, Msg: fmt.Sprintf(format, args...)}
}

// Detail is the message of an ErrInferUnavailable without the generic prefix,
// or err's text for any other error.
func Detail(err error) string {
	var u *UnavailableError
	if errors.As(err, &u) {
		return u.Msg
	}
	return err.Error()
}

// Kind is the category of an ErrInferUnavailable ("unreachable", "not ready",
// "credential refused", "redirect", "timeout", "model mismatch", ...), or ""
// for any other error. It never contains text from the server.
func Kind(err error) string {
	var u *UnavailableError
	if errors.As(err, &u) {
		return u.Kind
	}
	return ""
}

func unavailable(kind, format string, args ...any) error { return Unavailable(kind, format, args...) }

// redact removes the token from text that came from the network or from a Go
// error, and strips control characters.
func (c *Client) redact(s string) string {
	if c.token != "" {
		s = strings.ReplaceAll(s, c.token, "[redacted]")
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

type reply struct {
	status int
	body   []byte
	header http.Header
}

// roundTrip performs one request with the retry policy: it retries a dial error
// (nothing was sent) and HTTP 429, 502, 503 and 504, at most maxAttempts times,
// and nothing else. parent is the caller's context (a cancel is returned as it
// is); call is parent with the per-call timeout. jsonLen > 0: the body is that
// much JSON and then binary data.
func (c *Client) roundTrip(parent, call context.Context, method, path string, body []byte, jsonLen int, maxBody int64, retry bool) (*reply, error) {
	target := c.base.String()
	target = strings.TrimRight(target, "/") + path
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body) // rebuilt per attempt
		}
		req, err := http.NewRequestWithContext(call, method, target, rdr)
		if err != nil {
			return nil, fmt.Errorf("building the request: %s", c.redact(err.Error()))
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "gleann-plugin-docs")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
			if jsonLen > 0 {
				req.Header.Set("Content-Type", "application/octet-stream")
				req.Header.Set(headerLength, strconv.Itoa(jsonLen))
			}
		}
		if c.token != "" {
			if c.header == "" || strings.EqualFold(c.header, "Authorization") {
				req.Header.Set("Authorization", "Bearer "+c.token)
			} else {
				req.Header.Set(c.header, c.token)
			}
		}

		resp, err := c.hc.Do(req)
		var wait time.Duration
		switch {
		case err != nil:
			if perr := parent.Err(); perr != nil {
				return nil, perr
			}
			if call.Err() != nil {
				return nil, unavailable("timeout", "no answer within %s", c.timeout)
			}
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			var oe *net.OpError
			text := err.Error()
			if errors.As(err, &oe) && oe.Err != nil {
				text = oe.Op + ": " + oe.Err.Error() // without the address
			}
			lastErr = unavailable("unreachable", "%s", c.redact(text))
			if !retry || !errors.As(err, &oe) || oe.Op != "dial" {
				return nil, lastErr // sent, or a TLS error: not retried
			}
		default:
			r, rerr := c.readReply(resp, maxBody)
			if rerr != nil {
				if perr := parent.Err(); perr != nil {
					return nil, perr
				}
				if errors.Is(rerr, ErrResponseTooLarge) {
					return nil, rerr
				}
				if call.Err() != nil {
					return nil, unavailable("timeout", "no answer within %s", c.timeout)
				}
				return nil, unavailable("unreachable", "reading the response: %s", c.redact(rerr.Error()))
			}
			switch {
			case r.status >= 200 && r.status < 300:
				return r, nil
			case r.status >= 300 && r.status < 400:
				return nil, unavailable("redirect", "the server answered with a redirect (HTTP %d); redirects are not followed, use the final address", r.status)
			case r.status == 401 || r.status == 403:
				return nil, unavailable("credential refused", "the server refused the credential (HTTP %d)", r.status)
			case r.status == 429 || r.status == 502 || r.status == 503 || r.status == 504:
				lastErr = unavailable("not ready", "the server answered HTTP %d", r.status)
				wait = parseRetryAfter(r.header.Get("Retry-After"))
				if !retry {
					return nil, lastErr
				}
			default:
				se := &StatusError{Code: r.status, Msg: c.errorMessage(r.body)}
				if retry && modelGone(se) {
					return nil, unavailable("model not found", "the server no longer serves the model (HTTP %d)", r.status)
				}
				return nil, se
			}
		}
		if attempt == maxAttempts-1 {
			break
		}
		d := c.backoff(attempt)
		if wait > 0 {
			d = min(wait, maxRetryAfter)
		}
		if dl, ok := call.Deadline(); ok && c.now().Add(d).After(dl) {
			break // the wait would outlive the call
		}
		if err := c.sleep(call, d); err != nil {
			if perr := parent.Err(); perr != nil {
				return nil, perr
			}
			break
		}
	}
	return nil, lastErr
}

// modelGone reports whether an inference refusal means the model was removed
// or is not loaded (a rollout, an unload) rather than that this one request
// was bad: a 404, or an error text that says the model is not found, not
// ready or not loaded. Only an /infer call asks (the retry flag).
func modelGone(se *StatusError) bool {
	if se.Code == http.StatusNotFound {
		return true
	}
	switch se.Code {
	case http.StatusBadRequest, http.StatusConflict, http.StatusPreconditionFailed, http.StatusInternalServerError:
		m := strings.ToLower(se.Msg)
		return strings.Contains(m, "model") && (strings.Contains(m, "not found") || strings.Contains(m, "not ready") ||
			strings.Contains(m, "not loaded") || strings.Contains(m, "unloaded"))
	}
	return false
}

func (c *Client) backoff(attempt int) time.Duration {
	d := c.retry
	for i := 0; i < attempt; i++ {
		d *= 4
	}
	return c.jitterFn(d)
}

func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

// readReply reads the body: an error status up to 4 KiB, a success up to
// maxBody.
func (c *Client) readReply(resp *http.Response, maxBody int64) (*reply, error) {
	defer resp.Body.Close()
	limit := maxBody
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if !ok {
		limit = errBodyRead
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		if ok {
			return nil, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, limit)
		}
		b = b[:limit]
	}
	return &reply{status: resp.StatusCode, body: b, header: resp.Header}, nil
}

// errorMessage turns an error body into a short, single-line message: the
// server's "error" member when it has one, control characters removed and the
// token redacted, at most errMsgMax bytes.
func (c *Client) errorMessage(body []byte) string {
	msg := string(body)
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	msg = strings.Join(strings.Fields(c.redact(msg)), " ")
	if len(msg) > errMsgMax {
		msg = strings.ToValidUTF8(msg[:errMsgMax], "") + "..."
	}
	return msg
}

// acquire takes an inflight slot, or fails when ctx ends first.
func (c *Client) acquire(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) release() { <-c.sem }

// Ready asks GET /v2/health/ready. Any answer but 200 is ErrInferUnavailable.
// It does not retry; the caller probes again later.
func (c *Client) Ready(ctx context.Context) error {
	_, err := c.roundTrip(ctx, ctx, http.MethodGet, "/v2/health/ready", nil, 0, errBodyRead, false)
	if err == nil {
		return nil
	}
	var se *StatusError
	if errors.As(err, &se) {
		return unavailable("not ready", "the server is not ready (HTTP %d)", se.Code)
	}
	return err
}

// ModelReady asks GET /v2/models/{name}/ready. A server without that
// endpoint (404) is not an error; the metadata call decides then.
func (c *Client) ModelReady(ctx context.Context, m ModelRef) error {
	_, err := c.roundTrip(ctx, ctx, http.MethodGet, m.path()+"/ready", nil, 0, errBodyRead, false)
	var se *StatusError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &se) && se.Code == http.StatusNotFound:
		return nil
	case errors.As(err, &se):
		return unavailable("not ready", "model %q is not ready (HTTP %d)", m.String(), se.Code)
	}
	return err
}

// TensorMeta describes one tensor of a model.
type TensorMeta struct {
	Name     string  `json:"name"`
	Datatype string  `json:"datatype"`
	Shape    []int64 `json:"shape"`
}

// Metadata is the answer of GET /v2/models/{name}.
type Metadata struct {
	Name     string       `json:"name"`
	Platform string       `json:"platform"`
	Inputs   []TensorMeta `json:"inputs"`
	Outputs  []TensorMeta `json:"outputs"`
}

// ModelMetadata asks GET /v2/models/{name}[/versions/{v}].
func (c *Client) ModelMetadata(ctx context.Context, m ModelRef) (*Metadata, error) {
	r, err := c.roundTrip(ctx, ctx, http.MethodGet, m.path(), nil, 0, metadataMax, false)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) {
			return nil, unavailable("model not found", "model %q: the server answered HTTP %d", m.String(), se.Code)
		}
		return nil, err
	}
	var md Metadata
	if err := json.Unmarshal(r.body, &md); err != nil {
		return nil, unavailable("model mismatch", "model %q: the metadata is not valid JSON", m.String())
	}
	return &md, nil
}

// OutputSpec names an output to request and the most values it may carry.
type OutputSpec struct {
	Name        string
	MaxElements int
}

// Infer runs the model on inputs and returns the requested outputs in order.
// The response is read through a limit computed from the outputs' MaxElements
// (and capped by Options.MaxResponseBytes), and its declared shapes must fit them.
//
// A binary call that the server refuses is sent once more as JSON, because a
// server without the extension cannot be told from one that rejects the input.
// After binaryRefusals such calls in a row that JSON got through, the client
// stays with JSON.
func (c *Client) Infer(ctx context.Context, m ModelRef, inputs []Tensor, outputs []OutputSpec) ([]Tensor, error) {
	names := make([]string, len(outputs))
	var total int64
	for i, o := range outputs {
		names[i] = o.Name
		total += int64(o.MaxElements)
	}
	var body []byte
	var jsonLen int
	var err error
	binary := c.Binary()
	if binary {
		body, jsonLen, err = encodeBinary(inputs, names)
	} else {
		body, err = encodeRequest(inputs, names)
	}
	if err != nil {
		return nil, err
	}
	bound := min(total*jsonBytesPerValue+jsonSlack, c.maxResp)

	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer c.release()
	call, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	r, err := c.roundTrip(ctx, call, http.MethodPost, m.path()+"/infer", body, jsonLen, bound, true)
	var refusal *StatusError
	switch {
	case binary && err == nil:
		c.refused.Store(0)
	case binary && errors.As(err, &refusal) && slices.Contains(binaryRefused, refusal.Code):
		if body, err = encodeRequest(inputs, names); err != nil {
			return nil, err
		}
		r, err = c.roundTrip(ctx, call, http.MethodPost, m.path()+"/infer", body, 0, bound, true)
		var again *StatusError
		if errors.As(err, &again) { // not the encoding: the server refuses the input
			return nil, fmt.Errorf("model %q: %w (as JSON: HTTP %d)", m.String(), refusal, again.Code)
		}
		if err == nil && c.refused.Add(1) == binaryRefusals {
			log.Printf("[infer] the server refuses binary tensors (HTTP %d) and takes the same calls as JSON: going on with JSON. Turn infer_binary / GLEANN_DOCS_INFER_BINARY off", refusal.Code)
		}
	}
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return nil, fmt.Errorf("model %q: %w (raise the response limit, or the server returns more than the request implies)", m.String(), err)
		}
		var se *StatusError
		if errors.As(err, &se) && se.Code == http.StatusRequestEntityTooLarge {
			return nil, fmt.Errorf("model %q: the server refuses requests this large (HTTP 413); raise its body limit: %w", m.String(), err)
		}
		return nil, err
	}
	out, err := decodeReply(r, outputs)
	if err != nil {
		return nil, fmt.Errorf("model %q: %w", m.String(), err)
	}
	return out, nil
}
