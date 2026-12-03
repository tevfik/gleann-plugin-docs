// Package oip is a small client for the Open Inference Protocol (the KServe V2
// REST API), the HTTP interface that Triton, OpenVINO Model Server, KServe and
// MLServer, among others, expose. It speaks JSON with FP32 tensors, never
// follows a redirect, bounds every response by what the request asks for and
// never logs or returns the credential it was given.
//
// The package is pure Go and knows nothing about the models it is used with.
package oip

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// ParseBaseURL validates the address of an inference server: http or https, a
// host, no user name or password (the credential goes in the token), no query
// and no fragment. A path prefix is allowed ("https://gw.example/inference").
func ParseBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("the server address is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("the server address is not a valid URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("the server address must start with http:// or https://")
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("the server address has no host")
	}
	if u.User != nil {
		return nil, fmt.Errorf("the server address must not contain a user name or password; use the token setting")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("the server address must not contain a query or fragment")
	}
	return u, nil
}

// NormalizeURL returns a canonical form of a server address, so that two
// spellings of one address compare equal: the scheme and host in lower case,
// the default port dropped and trailing slashes removed. It returns "" for an
// empty address and the trimmed input for one it cannot parse (which then only
// equals itself).
func NormalizeURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + host + path
}

// SameServer reports whether two addresses name the same server. It is false
// when either does not parse as a valid address, so an unclear edit is treated
// as a move.
func SameServer(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" && b == "" {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	if _, err := ParseBaseURL(a); err != nil {
		return false
	}
	if _, err := ParseBaseURL(b); err != nil {
		return false
	}
	return NormalizeURL(a) == NormalizeURL(b)
}

// IsLoopback reports whether the host of u is this machine.
func IsLoopback(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

var headerTokenRe = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// ValidAuthHeader checks the name of a custom credential header: an HTTP
// token that does not collide with a header the transport owns.
func ValidAuthHeader(name string) error {
	if name == "" {
		return nil
	}
	if !headerTokenRe.MatchString(name) || len(name) > 64 {
		return fmt.Errorf("%q is not a valid header name", name)
	}
	l := strings.ToLower(name)
	switch {
	case l == "host", l == "transfer-encoding", l == "connection", l == "upgrade", l == "te", l == "trailer",
		l == "accept", l == "accept-encoding", l == "user-agent", l == "cookie",
		strings.HasPrefix(l, "content-"), strings.HasPrefix(l, "inference-"), strings.HasPrefix(l, "proxy-"):
		return fmt.Errorf("the %s header cannot carry the token", name)
	}
	return nil
}

// ValidModelRef checks "name" or "name@version".
var modelRefRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}(@[0-9]{1,9})?$`)

// ModelRef names a model on the server, optionally with a version.
type ModelRef struct {
	Name    string
	Version string
}

// ParseModelRef parses "name" or "name@version".
func ParseModelRef(s string) (ModelRef, error) {
	s = strings.TrimSpace(s)
	if !modelRefRe.MatchString(s) || strings.HasPrefix(s, "..") || s == "." {
		return ModelRef{}, fmt.Errorf("%q is not a valid model name (letters, digits, _ . - and an optional @version)", s)
	}
	name, ver, _ := strings.Cut(s, "@")
	return ModelRef{Name: name, Version: ver}, nil
}

func (m ModelRef) String() string {
	if m.Version != "" {
		return m.Name + "@" + m.Version
	}
	return m.Name
}

// path is the model's endpoint prefix, "/v2/models/{name}[/versions/{v}]".
func (m ModelRef) path() string {
	p := "/v2/models/" + url.PathEscape(m.Name)
	if m.Version != "" {
		p += "/versions/" + url.PathEscape(m.Version)
	}
	return p
}
