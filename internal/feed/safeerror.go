package feed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/internal/sdkerr"
)

const (
	redactedPlaceholder = "[REDACTED]"
	// leakWindow is the length of a piece of the token that, found anywhere in
	// a broker's text, makes the whole text untrustworthy.
	leakWindow = 8
)

// safeError is an error that left the AMQP path. It holds only text that has
// been through redaction and the safe values built from the broker's reply; the
// original library error is not kept, so nothing reachable through the chain
// carries the access token.
type safeError struct {
	msg   string
	chain []error
}

func (e *safeError) Error() string   { return e.msg }
func (e *safeError) Unwrap() []error { return e.chain }

// Format keeps every verb (%+v, %#v) from printing anything but the text.
func (e *safeError) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, e.msg) }

// keptSentinels are matched by identity, carry no text from the broker, and are
// what callers branch on. The *amqp.Error values among them are the library's
// own fixed-text errors (a refused login, an unknown vhost, an exhausted
// channel space), never a broker's reply.
var keptSentinels = []error{
	context.Canceled, context.DeadlineExceeded, ErrAlreadyClosed, sdkerr.ErrClosed,
	amqp.ErrClosed, amqp.ErrChannelMax, amqp.ErrSASL, amqp.ErrCredentials, amqp.ErrVhost,
	amqp.ErrSyntax, amqp.ErrFrame, amqp.ErrFrameTooLarge, amqp.ErrCommandInvalid,
	amqp.ErrUnexpectedFrame, amqp.ErrFieldType,
}

// safeError builds the SDK error for err, an error that came out of the AMQP
// library. The access token is never in it, in any encoding.
func (c *Client) safeError(err error) error {
	tok := ""
	if c.cfg != nil {
		if t := c.cfg.AccessToken(); t != nil {
			tok = *t
		}
	}
	return newSafeError(err, tok)
}

func newSafeError(err error, token string) error {
	if err == nil {
		return nil
	}
	var chain []error
	for _, s := range keptSentinels {
		if errors.Is(err, s) && !containsForm(s.Error(), token) {
			chain = append(chain, s)
		}
	}
	// Network-level errors (refused, reset, timeout) carry host:port only;
	// they stay in the chain so errors.Is(syscall.ECONNREFUSED) and
	// errors.As(*net.OpError) keep working, but only when their own text is
	// free of the token. Text-bearing errors (the AMQP reply, a URL error with
	// the URI) are never kept.
	if kept := networkErrors(err, token); len(kept) > 0 {
		chain = append(chain, kept...)
	}
	msg := err.Error()
	var ae *amqp.Error
	if errors.As(err, &ae) && ae != amqp.ErrClosed {
		be := &sdkerr.BrokerError{Code: ae.Code, Server: ae.Server, Recover: ae.Recover}
		var shown string
		if reason, ok := safeReason(ae.Reason, token); ok {
			be.Reason = reason
			shown = be.Error()
		} else {
			shown = fmt.Sprintf("gosdk: broker error (code %d): reason withheld", ae.Code)
		}
		msg = strings.ReplaceAll(msg, ae.Error(), shown)
		chain = append(chain, be)
	}
	msg, ok := redactText(msg, token)
	if !ok {
		// A piece of the token is left in a text that is not the broker's
		// reason: keep a fixed text, and the code when there is one.
		msg = "feed: error (details withheld: the text matched the access token)"
		var be *sdkerr.BrokerError
		for _, c := range chain {
			if b, isBroker := c.(*sdkerr.BrokerError); isBroker { //nolint:errorlint // the chain holds only the values built above, matched node by node
				be = b
			}
		}
		if be != nil {
			msg = fmt.Sprintf("gosdk: broker error (code %d): details withheld", be.Code)
		}
	}
	return &safeError{msg: msg, chain: chain}
}

// networkErrors returns the *net.OpError, *os.SyscallError and syscall.Errno
// values found in err's graph whose text does not carry the token. It does not
// descend into a kept error (its own chain is its own).
func networkErrors(err error, token string) []error {
	var out []error
	var walk func(e error)
	walk = func(e error) {
		if e == nil {
			return
		}
		switch e.(type) { //nolint:errorlint // walking the graph node by node; errors.As would skip the nodes under a kept one
		case *net.OpError, *os.SyscallError, syscall.Errno:
			if _, ok := redactText(e.Error(), token); ok && !containsForm(e.Error(), token) {
				out = append(out, e)
				return
			}
		}
		switch u := e.(type) { //nolint:errorlint // walking the graph node by node
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		case interface{ Unwrap() []error }:
			for _, c := range u.Unwrap() {
				walk(c)
			}
		}
	}
	walk(err)
	return out
}

// containsForm reports whether s contains the token in any encoding.
func containsForm(s, token string) bool {
	if token == "" {
		return false
	}
	for _, f := range tokenEncodings(token) {
		if strings.Contains(s, f) {
			return true
		}
	}
	return false
}

// safeReason is the broker's reason as BrokerError carries it: redacted,
// escaped to one bounded line, and redacted again, because escaping can write
// the token (a token holding a literal `\n` comes back when the reason holds a
// newline). ok is false when the text cannot be made safe.
func safeReason(reason, token string) (string, bool) {
	reason, ok := redactText(reason, token)
	if !ok {
		return "", false
	}
	return redactText(escapeReason(reason), token)
}

// reasonMaxLen bounds the broker reason carried in an error.
const reasonMaxLen = 256

// escapeReason makes the broker's text one bounded line: control characters,
// newlines and quotes are escaped the way strconv.Quote does, so a reason
// cannot forge a log line.
func escapeReason(s string) string {
	q := strconv.Quote(s)
	q = q[1 : len(q)-1]
	if len(q) > reasonMaxLen {
		cut := reasonMaxLen
		for cut > 0 && !utf8.RuneStart(q[cut]) {
			cut--
		}
		q = q[:cut] + "…"
	}
	return q
}

// redactText replaces every form of the token in s. ok is false when a long
// piece of the token is still there afterwards (a partial echo): the text
// cannot be made safe and the caller must not use it.
func redactText(s, token string) (string, bool) {
	if token == "" || s == "" {
		return s, true
	}
	forms := tokenEncodings(token)
	for _, f := range forms {
		s = strings.ReplaceAll(s, f, redactedPlaceholder)
	}
	for _, f := range forms {
		// A form shorter than the window can be formed again by the
		// replacement when it overlaps the placeholder.
		if strings.Contains(s, f) {
			return "", false
		}
		for i := 0; i+leakWindow <= len(f); i++ {
			if strings.Contains(s, f[i:i+leakWindow]) {
				return "", false
			}
		}
	}
	return s, true
}

// tokenEncodings lists the ways the token can appear in a reply or a library
// error: raw, Go-quoted (amqp091 renders the reason with %q), query, path and
// URL-userinfo escaped. Longest first, so a form is not cut by a shorter one.
func tokenEncodings(token string) []string {
	quoted := strconv.Quote(token)
	seen := map[string]bool{}
	var out []string
	for _, f := range []string{
		token,
		quoted[1 : len(quoted)-1],
		url.QueryEscape(token),
		url.PathEscape(token),
		strings.TrimSuffix(url.UserPassword(token, "").String(), ":"),
	} {
		if f != "" && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}
