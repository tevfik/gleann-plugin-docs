package engine

import (
	"bytes"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

// TextEncodingEnv names the encoding of text files that are not UTF-8 and do not
// say what they are (a WHATWG label such as windows-1252 or iso-8859-9).
const TextEncodingEnv = "GLEANN_DOCS_TEXT_ENCODING"

// defaultTextEncoding is Windows-1252 with the Turkish letters in place of six
// Icelandic ones, so it reads Western European files as well.
const defaultTextEncoding = "windows-1254"

var textEncodingWarn sync.Once

// fallbackEncoding is the encoding named by TextEncodingEnv, or the default.
func fallbackEncoding() string {
	v := strings.TrimSpace(os.Getenv(TextEncodingEnv))
	if v == "" {
		return defaultTextEncoding
	}
	if e, _ := charset.Lookup(v); e == nil {
		textEncodingWarn.Do(func() {
			log.Printf("[docling-eif] %s=%q is not a known encoding; using %s", TextEncodingEnv, v, defaultTextEncoding)
		})
		return defaultTextEncoding
	}
	return v
}

// decodeText returns the text of a file as UTF-8. A byte order mark decides;
// UTF-8 stays as it is, with a few damaged bytes replaced; anything else is read
// in the declared encoding, or without one in the fallback encoding.
func decodeText(b []byte, declared string) string {
	switch {
	case bytes.HasPrefix(b, []byte("\xef\xbb\xbf")):
		return strings.ToValidUTF8(string(b[3:]), "\uFFFD")
	case bytes.HasPrefix(b, []byte("\xff\xfe")):
		return decodeAs(b[2:], "utf-16le")
	case bytes.HasPrefix(b, []byte("\xfe\xff")):
		return decodeAs(b[2:], "utf-16be")
	case utf8.Valid(b):
		return string(b)
	case mostlyUTF8(b):
		return strings.ToValidUTF8(string(b), "\uFFFD")
	case declared != "":
		return decodeAs(b, declared)
	}
	return decodeAs(b, fallbackEncoding())
}

func decodeAs(b []byte, label string) string {
	if e, name := charset.Lookup(label); e != nil && name != "utf-8" {
		if out, err := e.NewDecoder().Bytes(b); err == nil {
			return string(out)
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// mostlyUTF8 reports whether b has more multi-byte UTF-8 characters than bytes
// that do not belong to one. Text in a single-byte encoding hardly ever has any.
func mostlyUTF8(b []byte) bool {
	good, bad := 0, 0
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		switch {
		case r == utf8.RuneError && n == 1:
			bad++
		case n > 1:
			good++
		}
		b = b[n:]
	}
	return good > bad
}

var xmlEncodingRe = regexp.MustCompile(`^\s*<\?xml[^>]*\sencoding\s*=\s*["']([^"']+)`)

// htmlCharset is the encoding an HTML file declares in its XML declaration or in
// a meta element, or "".
func htmlCharset(b []byte) string {
	head := b[:min(len(b), 1024)]
	if m := xmlEncodingRe.FindSubmatch(head); m != nil {
		return string(m[1])
	}
	if !bytes.Contains(bytes.ToLower(head), []byte("charset")) {
		return "" // DetermineEncoding would guess
	}
	_, name, _ := charset.DetermineEncoding(head, "")
	return name
}
