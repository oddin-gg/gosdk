package utils

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// payloadPreviewBytes bounds the escaped payload prefix included in
// diagnostic logs for malformed feed bodies.
const payloadPreviewBytes = 256

// PayloadPreview renders a BOUNDED diagnostic form of an untrusted
// payload for logging: total length, a SHA-256 prefix (correlate
// occurrences without retaining content), and an escaped, truncated
// prefix. Malformed feed bodies are attacker-/upstream-controlled and
// unbounded — logging them whole (pre-fix `string(d.Body)` / `%v` of
// the message struct) risked huge transient allocations, log-I/O
// pressure and disk exhaustion under a malformed-message flood, and
// wholesale disclosure of proprietary feed payloads in log storage.
// strconv.Quote escapes control bytes so a crafted payload cannot
// inject log lines or terminal escapes.
func PayloadPreview(b []byte) string {
	sum := sha256.Sum256(b)
	preview := b
	truncated := ""
	if len(preview) > payloadPreviewBytes {
		preview = preview[:payloadPreviewBytes]
		truncated = "…"
	}
	return fmt.Sprintf("len=%d sha256=%x preview=%s%s", len(b), sum[:8], strconv.Quote(string(preview)), truncated)
}

// routePreviewBytes bounds the escaped routing-key form included in
// diagnostic logs. AMQP shortstr allows up to 255 bytes; the bound is
// belt-and-braces against pathological keys.
const routePreviewBytes = 128

// RoutePreview renders an untrusted AMQP routing key for logging:
// escaped via strconv.Quote (so a publisher-controlled key carrying
// CR/LF or terminal escapes cannot forge log lines — the same defense
// PayloadPreview applies to the delivery body) and length-capped.
// slog's stock handlers escape the message themselves; this protects
// consumers that supply their own handler via WithLogger.
func RoutePreview(route string) string {
	truncated := ""
	if len(route) > routePreviewBytes {
		route = route[:routePreviewBytes]
		truncated = "…"
	}
	return strconv.Quote(route) + truncated
}

// identifierPreviewBytes bounds the escaped prefix of a publisher-supplied
// identifier included in an error message. A genuine URN is a few dozen
// bytes; the payload itself may be up to the feed message size limit.
const identifierPreviewBytes = 64

// IdentifierPreview renders an untrusted identifier taken from a feed
// payload (an event id) for an error message that is logged per delivery:
// an escaped prefix of at most identifierPreviewBytes bytes plus the full
// length, so the message stays small however large the payload value is,
// and CR/LF or terminal escapes cannot forge log lines (strconv.Quote).
func IdentifierPreview(id string) string {
	prefix := id
	truncated := ""
	if len(prefix) > identifierPreviewBytes {
		prefix = prefix[:identifierPreviewBytes]
		truncated = "…"
	}
	return fmt.Sprintf("%s%s (len=%d)", strconv.Quote(prefix), truncated, len(id))
}

// errorPreviewBytes bounds the escaped error text included in a log line.
const errorPreviewBytes = 256

// previewError is the bounded form of an error derived from an untrusted
// payload: its text is already cut and escaped.
type previewError struct{ text string }

func (e previewError) Error() string { return e.text }

// ErrorPreview renders an error derived from an untrusted payload for
// logging, as an error value whose Error() is the error text cut to
// errorPreviewBytes bytes, with the full length appended when it was cut.
// Decoder errors can carry a whole attribute value (a strconv.NumError holds
// its input), and the payload may be up to the feed message size limit, so
// logging err itself is unbounded. Control and non-printable characters and
// invalid UTF-8 are escaped (as strconv.Quote does) so that CR/LF or
// terminal escapes cannot forge log lines, also in a handler that writes
// strings as they are; quotes are left alone, as a logging handler quotes
// the value itself. Returns nil for a nil error.
func ErrorPreview(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	suffix := ""
	if len(msg) > errorPreviewBytes {
		suffix = fmt.Sprintf("… (len=%d)", len(msg))
		msg = msg[:errorPreviewBytes]
	}
	return previewError{escapeUnprintable(msg) + suffix}
}

// escapeUnprintable escapes what strconv.Quote would escape, except the
// double quote.
func escapeUnprintable(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '"' || (r != '\\' && strconv.IsPrint(r)):
			b.WriteRune(r)
		default:
			q := strconv.QuoteRune(r) // 'x' with its quotes
			b.WriteString(q[1 : len(q)-1])
		}
		i += size
	}
	return b.String()
}

// EnsureXMLEOF consumes dec's remaining token stream, permitting only
// trailing whitespace, comments, processing instructions, and
// directives. Both XML decode paths (feed messages, API responses)
// call it after decoding the root element: without the check, a body
// carrying a second document after the first root decoded
// "successfully" while the trailer was silently discarded.
func EnsureXMLEOF(dec *xml.Decoder) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch t := tok.(type) {
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return fmt.Errorf("trailing content after document root")
			}
		case xml.Comment, xml.ProcInst, xml.Directive:
			// benign trailer
		default:
			return fmt.Errorf("trailing document/content after root (%T)", tok)
		}
	}
}
