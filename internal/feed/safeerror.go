package feed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"reflect"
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
		if errors.Is(err, s) && cleanText(s.Error(), token) {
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
		reason, reasonOK := safeReason(ae.Reason, token)
		if reasonOK {
			be.Reason = reason
		}
		if !cleanText(be.Error(), token) {
			// a token short enough to appear in the fixed prefix or the code: the
			// text is checked against it as the reason is
			sdkerr.WithText(be, neutralText(token,
				fmt.Sprintf("broker error (code %d)", ae.Code),
				"broker error"))
		}
		shown := be.Error()
		if !reasonOK {
			shown = neutralText(token,
				fmt.Sprintf("gosdk: broker error (code %d): reason withheld", ae.Code),
				fmt.Sprintf("gosdk: broker error (code %d): reason not shown", ae.Code),
				be.Error())
		}
		msg = strings.ReplaceAll(msg, ae.Error(), shown)
		chain = append(chain, be)
	}
	msg, ok := redactText(msg, token)
	if !ok {
		// A piece of the token is left in a text that is not the broker's
		// reason: keep a fixed text, and the code when there is one.
		var be *sdkerr.BrokerError
		for _, c := range chain {
			if b, isBroker := c.(*sdkerr.BrokerError); isBroker { //nolint:errorlint // the chain holds only the values built above, matched node by node
				be = b
			}
		}
		if be != nil {
			msg = neutralText(token,
				fmt.Sprintf("gosdk: broker error (code %d): details withheld", be.Code),
				fmt.Sprintf("gosdk: broker error (code %d): details not shown", be.Code),
				fmt.Sprintf("gosdk: broker error (code %d)", be.Code))
		} else {
			msg = neutralText(token,
				"feed: error (details withheld: the text matched the access token)",
				"feed: error (details not shown)",
				"feed: error")
		}
	}
	return &safeError{msg: msg, chain: chain}
}

// networkErrors returns the *net.OpError, *os.SyscallError and syscall.Errno
// values found in err's graph that are safe to keep: nothing in their own graph
// can carry the URI or the token. It does not descend into a kept error.
func networkErrors(err error, token string) []error {
	var out []error
	var walk func(e error)
	walk = func(e error) {
		if e == nil {
			return
		}
		switch e.(type) { //nolint:errorlint // walking the graph node by node; errors.As would skip the nodes under a kept one
		case *net.OpError, *os.SyscallError, syscall.Errno:
			if safeNetworkGraph(e, token) {
				out = append(out, e)
				return
			}
		}
		for _, c := range unwrapAll(e) {
			walk(c)
		}
	}
	walk(err)
	return out
}

// safeNetworkGraph reports whether every error in e's graph is a known network
// error (see knownNetworkError) whose text is free of the token. A cause of
// any other type, even with harmless text of its own, could wrap or hold the
// URI (a *url.Error does), so it makes the whole graph unsafe to keep.
func safeNetworkGraph(e error, token string) bool {
	if e == nil {
		return true
	}
	if !knownNetworkError(e) {
		return false
	}
	if !cleanText(e.Error(), token) {
		return false
	}
	for _, c := range unwrapAll(e) {
		if !safeNetworkGraph(c, token) {
			return false
		}
	}
	return true
}

// knownNetworkError reports whether e is one of the errors the standard
// library's dial path returns, each holding nothing but its text and the
// causes it unwraps to.
func knownNetworkError(e error) bool {
	switch v := e.(type) { //nolint:errorlint // classifying one node; its causes are checked by the caller
	case *net.OpError:
		return knownAddr(v.Source) && knownAddr(v.Addr)
	case *os.SyscallError, syscall.Errno, *net.DNSError, *net.AddrError:
		return true
	}
	switch e {
	case context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded, net.ErrClosed: //nolint:errorlint // identity of fixed values
		return true
	}
	// net's own fixed-text values that wrap nothing (the cancelled and the
	// timed-out dial come back as unexported types of package net).
	if len(unwrapAll(e)) > 0 {
		return false
	}
	t := reflect.TypeOf(e)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() == "net"
}

// knownAddr reports whether a is an address type of package net: its text is
// the address and nothing else.
func knownAddr(a net.Addr) bool {
	switch a.(type) {
	case nil, *net.TCPAddr, *net.UDPAddr, *net.IPAddr, *net.UnixAddr:
		return true
	}
	return false
}

// unwrapAll returns the errors e wraps, through Unwrap() error or
// Unwrap() []error.
func unwrapAll(e error) []error {
	switch u := e.(type) { //nolint:errorlint // walking the graph node by node
	case interface{ Unwrap() error }:
		if c := u.Unwrap(); c != nil {
			return []error{c}
		}
	case interface{ Unwrap() []error }:
		return u.Unwrap()
	}
	return nil
}

// neutralText returns the first of texts that holds no piece of the token,
// so the fixed text that replaces a withheld one cannot itself leak a piece
// (a token can share 8 bytes with any fixed text). If every one does, it
// returns "-" or "?", too short to hold a piece and not both the token.
func neutralText(token string, texts ...string) string {
	for _, t := range append(texts, "-") {
		if cleanText(t, token) {
			return t
		}
	}
	return "?"
}

// cleanText reports whether s holds neither a form of the token nor a long
// piece of one: there is nothing to redact.
func cleanText(s, token string) bool {
	r, ok := redactText(s, token)
	return ok && r == s
}

// safeReason is the broker's reason as BrokerError carries it: redacted,
// escaped to one line, redacted again (escaping can write the token: a token
// holding a literal `\n` comes back when the reason holds a newline), and then
// cut to at most reasonMaxLen bytes. ok is false when the text cannot be made
// safe.
func safeReason(reason, token string) (string, bool) {
	reason, ok := redactText(reason, token)
	if !ok {
		return "", false
	}
	reason, ok = redactText(escapeReason(reason), token)
	if !ok {
		return "", false
	}
	reason = boundReason(reason)
	// The cut only drops a tail and adds the ellipsis; checked anyway.
	if !cleanText(reason, token) {
		return "", false
	}
	return reason, true
}

// reasonMaxLen bounds the broker reason carried in an error, in bytes.
const reasonMaxLen = 256

// ellipsis marks a reason that was cut.
const ellipsis = "…"

// escapeReason makes the broker's text one line: control characters, newlines
// and quotes are escaped the way strconv.Quote does, so a reason cannot forge a
// log line.
func escapeReason(s string) string {
	q := strconv.Quote(s)
	return q[1 : len(q)-1]
}

// boundReason cuts s on a rune boundary so that it, with the ellipsis, is at
// most reasonMaxLen bytes.
func boundReason(s string) string {
	if len(s) <= reasonMaxLen {
		return s
	}
	cut := reasonMaxLen - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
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
