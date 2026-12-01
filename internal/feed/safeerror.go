package feed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"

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
// what callers branch on.
var keptSentinels = []error{context.Canceled, context.DeadlineExceeded, amqp.ErrClosed, ErrAlreadyClosed, sdkerr.ErrClosed}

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
		if errors.Is(err, s) {
			chain = append(chain, s)
		}
	}
	msg := err.Error()
	var ae *amqp.Error
	if errors.As(err, &ae) && ae != amqp.ErrClosed {
		be := &sdkerr.BrokerError{Code: ae.Code, Reason: redactText(ae.Reason, token), Server: ae.Server, Recover: ae.Recover}
		msg = strings.ReplaceAll(msg, ae.Error(), be.Error())
		chain = append(chain, be)
	}
	msg = redactText(msg, token)
	return &safeError{msg: msg, chain: chain}
}

// redactText replaces every form of the token in s. If a long piece of the
// token is still there afterwards (a partial echo), the text cannot be made
// safe and is dropped.
func redactText(s, token string) string {
	if token == "" || s == "" {
		return s
	}
	forms := tokenEncodings(token)
	for _, f := range forms {
		s = strings.ReplaceAll(s, f, redactedPlaceholder)
	}
	for _, f := range forms {
		for i := 0; i+leakWindow <= len(f); i++ {
			if strings.Contains(s, f[i:i+leakWindow]) {
				return ""
			}
		}
	}
	return s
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
