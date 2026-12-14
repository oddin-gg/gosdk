package feed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/internal/config"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/sdkerr"
	"github.com/oddin-gg/gosdk/types"
)

type dialTestConfig struct {
	config.Config
	token string
}

func (c dialTestConfig) AccessToken() *string   { return &c.token }
func (c dialTestConfig) MQURL() (string, error) { return "mq.example.invalid", nil }
func (c dialTestConfig) MessagingPort() int     { return 5671 }

type dialTestDetails struct{ types.BookmakerDetail }

func (dialTestDetails) VirtualHost() string { return "/v" }

type dialTestProbe struct{}

func (dialTestProbe) BookmakerDetails(context.Context) (types.BookmakerDetail, error) {
	return dialTestDetails{}, nil
}

// tokenForms lists the renderings of a token a broker reply or a library can
// produce: raw, Go-quoted, query/path/userinfo escaped.
func tokenForms(tok string) []string {
	quoted := strconv.Quote(tok)
	return []string{
		tok,
		quoted[1 : len(quoted)-1],
		url.QueryEscape(tok),
		url.PathEscape(tok),
		strings.TrimSuffix(url.UserPassword(tok, "").String(), ":"),
	}
}

// A broker refusal can quote the user name, which is the access token, in any
// of several encodings. Nothing that leaves the SDK's dial may carry the token
// in any form, and the original library error must not be reachable.
func TestDialErrorNeverCarriesTheToken(t *testing.T) {
	tokens := []string{
		`dummyAAAA/BBBBsecretpart+x`,
		`dummy"AAAA\BBBB@secret%part+x/y`,
		`dummy AAAA@BBBB:secret;part?x#y&z=1`, // userinfo form differs from path and query forms
	}
	for _, tok := range tokens {
		forms := tokenForms(tok)
		reasons := map[string]string{
			"raw":    "ACCESS_REFUSED - access to vhost '/v' refused for user '" + tok + "'",
			"quoted": "ACCESS_REFUSED - user " + strconv.Quote(tok),
			"query":  "ACCESS_REFUSED - user '" + url.QueryEscape(tok) + "'",
			"path":   "ACCESS_REFUSED - user '" + url.PathEscape(tok) + "'",
			"userinfo": "ACCESS_REFUSED - user '" +
				strings.TrimSuffix(url.UserPassword(tok, "").String(), ":") + "'",
			"partial": "ACCESS_REFUSED - user '" + tok[:12] + "'",
		}
		for name, reason := range reasons {
			t.Run(fmt.Sprintf("%.6s/%s", tok, name), func(t *testing.T) {
				var logs bytes.Buffer
				c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
				c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) {
					return nil, &amqp.Error{Code: amqp.AccessRefused, Reason: reason}
				}

				_, err := c.dial(t.Context())
				if err == nil {
					t.Fatal("dial succeeded")
				}
				assertNoToken(t, err, tok, forms, &logs)
				if name == "partial" {
					return // a partial echo drops the reason text entirely
				}
				if !strings.Contains(err.Error(), "ACCESS_REFUSED") || !strings.Contains(err.Error(), "[REDACTED]") {
					t.Errorf("the reason was dropped instead of redacted: %s", err)
				}
			})
		}
	}
}

// The close notification of an established connection goes through the same
// safe constructor.
func TestSafeErrorCoversConnectionCloseNotifications(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	var logs bytes.Buffer
	c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
	err := c.safeError(&amqp.Error{Code: amqp.ConnectionForced, Reason: "closed for user " + strconv.Quote(tok), Server: true})
	assertNoToken(t, err, tok, tokenForms(tok), &logs)
	var be *sdkerr.BrokerError
	if !errors.As(err, &be) || be.Code != amqp.ConnectionForced || !be.Server {
		t.Errorf("the reply code is not reachable as *BrokerError: %v", err)
	}
}

// The sentinels callers branch on survive; a cancelled dial stays cancelled.
func TestSafeErrorKeepsSentinels(t *testing.T) {
	c := NewClient(dialTestConfig{token: "dummyAAAA"}, dialTestProbe{}, newJSONLogger(io.Discard))
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, amqp.ErrClosed, ErrAlreadyClosed} {
		if got := c.safeError(fmt.Errorf("wrapped: %w", sentinel)); !errors.Is(got, sentinel) {
			t.Errorf("errors.Is(%v) lost: %v", sentinel, got)
		}
	}
}

// fixedAMQPErrors are the library's own errors: fixed text, no broker content.
var fixedAMQPErrors = []*amqp.Error{
	amqp.ErrClosed, amqp.ErrChannelMax, amqp.ErrSASL, amqp.ErrCredentials, amqp.ErrVhost,
	amqp.ErrSyntax, amqp.ErrFrame, amqp.ErrFrameTooLarge, amqp.ErrCommandInvalid,
	amqp.ErrUnexpectedFrame, amqp.ErrFieldType,
}

// The library's fixed-text errors (a refused login, an unknown vhost, an
// exhausted channel space) stay matchable with errors.Is, returned bare or
// wrapped, and the reply code stays reachable as *BrokerError. A local close
// (amqp.ErrClosed) is no broker's reply and is no *BrokerError.
func TestSafeErrorKeepsTheLibrarySentinels(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	for _, sentinel := range fixedAMQPErrors {
		for name, in := range map[string]error{"bare": sentinel, "wrapped": fmt.Errorf("dial: %w", sentinel)} {
			t.Run(sentinel.Reason+"/"+name, func(t *testing.T) {
				var logs bytes.Buffer
				c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
				c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) { return nil, in }
				_, err := c.dial(t.Context())
				if !errors.Is(err, sentinel) {
					t.Errorf("errors.Is(%v) lost: %v", sentinel, err)
				}
				var be *sdkerr.BrokerError
				switch {
				case sentinel == amqp.ErrClosed:
					// the library's own close of a channel or connection: the client's,
					// no reply of the broker's
					if errors.As(err, &be) {
						t.Errorf("a local close is reported as a *BrokerError (code %d): %v", be.Code, err)
					}
				case !errors.As(err, &be) || be.Code != sentinel.Code:
					t.Errorf("the reply code is lost: %v", err)
				}
				assertNoToken(t, err, tok, tokenForms(tok), &logs)
			})
		}
	}
	// A token that happens to be part of a fixed text keeps that sentinel out.
	const short = "access to this vhost"
	err := newSafeError(fmt.Errorf("dial: %w", amqp.ErrVhost), short)
	if errors.Is(err, amqp.ErrVhost) {
		t.Errorf("a sentinel whose text carries the token was kept: %v", err)
	}
	assertNoToken(t, err, short, tokenForms(short), &bytes.Buffer{})
}

// walkErrors returns every error in err's graph, following both Unwrap() error
// and Unwrap() []error.
func walkErrors(err error) []error {
	var out []error
	var walk func(e error)
	walk = func(e error) {
		if e == nil {
			return
		}
		out = append(out, e)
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

// newJSONLogger is the SDK logger the tests give a client: JSON records, so a
// test can decode them and compare the values rather than escaped text.
func newJSONLogger(w io.Writer) *log.Logger {
	return log.New(slog.New(slog.NewJSONHandler(w, nil)))
}

// decodedLogValues decodes every JSON record in buf and returns every key and
// string value in them, unescaped.
func decodedLogValues(t *testing.T, buf []byte) []string {
	t.Helper()
	var out []string
	var collect func(v any)
	collect = func(v any) {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			for k, e := range x {
				out = append(out, k)
				collect(e)
			}
		case []any:
			for _, e := range x {
				collect(e)
			}
		}
	}
	for line := range bytes.Lines(buf) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("a log line is not a JSON record: %v: %s", err, line)
		}
		collect(rec)
	}
	return out
}

// leakPieces is what may not appear in any output: every form of the token
// and every 8-byte piece of each form.
func leakPieces(forms []string) []string {
	var out []string
	for _, f := range forms {
		out = append(out, f)
		for i := 0; i+leakWindow <= len(f); i++ {
			out = append(out, f[i:i+leakWindow])
		}
	}
	return out
}

// assertNoToken checks err, its whole graph, its formatting and the decoded
// records in logs (the client's JSON log output, plus a record of err).
func assertNoToken(t *testing.T, err error, tok string, forms []string, logs *bytes.Buffer) {
	t.Helper()
	var text bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Error("x", "err", err)
	slog.New(slog.NewJSONHandler(logs, nil)).Error("x", "err", err)
	texts := []string{
		err.Error(),
		fmt.Sprintf("%v|%+v|%#v|%s|%q", err, err, err, err, err),
		fmt.Sprintf("%v", fmt.Errorf("wrapped: %w", err)),
		text.String(),
		logs.String(),
	}
	texts = append(texts, decodedLogValues(t, logs.Bytes())...)
	for _, e := range walkErrors(err) {
		texts = append(texts, e.Error(), fmt.Sprintf("%#v %+v", e, e))
		switch v := e.(type) { //nolint:errorlint // inspecting each node of the graph, not searching it
		case *amqp.Error:
			if !slices.Contains(fixedAMQPErrors, v) {
				t.Errorf("an *amqp.Error is in the error graph: %#v", v)
			}
		case *url.Error:
			t.Errorf("a *url.Error (it carries the URI) is in the error graph: %#v", v)
		case *sdkerr.BrokerError:
			texts = append(texts, v.Reason)
		}
	}
	pieces := leakPieces(append(slices.Clone(forms), tok))
	for _, text := range texts {
		for _, form := range pieces {
			if strings.Contains(text, form) {
				t.Errorf("output contains %q: %s", form, text)
			}
		}
	}
}

type userinfoAddr struct{ tok string }

func (a userinfoAddr) Network() string { return "tcp" }
func (a userinfoAddr) String() string  { return a.tok + "@mq.example.invalid:5671" }

// TCP-level classification survives: refused, reset and timeouts stay
// matchable. An OpError whose own text carries the token is rebuilt instead.
func TestSafeErrorKeepsNetworkClassification(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5671},
		Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	var logs bytes.Buffer
	c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
	c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) { return nil, refused }
	_, err := c.dial(t.Context())
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("errors.Is(ECONNREFUSED) lost: %v", err)
	}
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		t.Errorf("errors.As(*net.OpError) lost: %v", err)
	}
	assertNoToken(t, err, tok, tokenForms(tok), &logs)

	leaky := &net.OpError{Op: "dial", Net: "tcp", Addr: userinfoAddr{tok}, Err: syscall.ECONNREFUSED}
	c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) { return nil, leaky }
	_, err = c.dial(t.Context())
	assertNoToken(t, err, tok, tokenForms(tok), &logs)
	if errors.As(err, &op) {
		t.Errorf("an OpError whose text carries the token was kept: %v", err)
	}

	// known types only, but the token is in the text of a cause
	dns := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: tok + "@mq.example.invalid"}}
	c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) { return nil, dns }
	_, err = c.dial(t.Context())
	assertNoToken(t, err, tok, tokenForms(tok), &logs)
	var dnsErr *net.DNSError
	if errors.As(err, &op) || errors.As(err, &dnsErr) {
		t.Errorf("a network error whose cause names the token was kept: %v", err)
	}
}

// benignCause has harmless text of its own but wraps another error.
type benignCause struct{ err error }

func (b benignCause) Error() string { return "connection refused" }
func (b benignCause) Unwrap() error { return b.err }

// benignCauses is the same with several wrapped errors.
type benignCauses struct{ errs []error }

func (b benignCauses) Error() string   { return "connection refused" }
func (b benignCauses) Unwrap() []error { return b.errs }

// hiddenURIAddr prints a plain address but holds the URI in a field.
type hiddenURIAddr struct{ uri string }

func (hiddenURIAddr) Network() string { return "tcp" }
func (hiddenURIAddr) String() string  { return "127.0.0.1:5671" }

// A network error whose own text is clean is kept only if nothing under it can
// carry the URI: an OpError over a benign-looking error that wraps the
// *url.Error is rebuilt, not kept.
func TestNetworkErrorWithAHiddenCredentialCauseIsRebuilt(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5671}
	cases := map[string]func(uri string) error{
		"op over benign over url.Error": func(uri string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Addr: addr,
				Err: benignCause{&url.Error{Op: "dial", URL: uri, Err: syscall.ECONNREFUSED}}}
		},
		"op over multi-error with url.Error": func(uri string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Addr: addr,
				Err: benignCauses{[]error{syscall.ECONNREFUSED, &url.Error{Op: "dial", URL: uri, Err: io.EOF}}}}
		},
		"syscall error over benign over url.Error": func(uri string) error {
			return &os.SyscallError{Syscall: "connect", Err: benignCause{&url.Error{Op: "dial", URL: uri, Err: io.EOF}}}
		},
		"op over an unknown cause": func(string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: benignCause{}}
		},
		"op with an unknown address type": func(uri string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Addr: hiddenURIAddr{uri}, Err: syscall.ECONNREFUSED}
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
			c.dialAMQP = func(uri string, _ amqp.Config) (*amqp.Connection, error) { return nil, build(uri) }
			_, err := c.dial(t.Context())
			if err == nil {
				t.Fatal("dial succeeded")
			}
			assertNoToken(t, err, tok, tokenForms(tok), &logs)
			var op *net.OpError
			var sc *os.SyscallError
			if errors.As(err, &op) || errors.As(err, &sc) {
				t.Errorf("a network error with an unknown cause was kept: %v", err)
			}
			if !strings.Contains(err.Error(), "connection refused") {
				t.Errorf("the text is lost: %v", err)
			}
		})
	}
}

// A credential-bearing *url.Error can sit below a clean, allowed error: behind
// a *net.DNSError's UnwrapErr, more than one level down. The graph holding it
// is rebuilt, and a safe refused error elsewhere in the same graph stays
// matchable.
func TestUnsafeCauseBehindAnAllowedErrorIsNotKept(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5671}
	hiddenURL := func(uri string) error {
		return &net.DNSError{Err: "no such host", Name: "mq.example.invalid",
			UnwrapErr: &net.DNSError{Err: "server misbehaving", Name: "mq.example.invalid",
				UnwrapErr: benignCause{&url.Error{Op: "dial", URL: uri, Err: io.EOF}}}}
	}
	refused := func() error { return os.NewSyscallError("connect", syscall.ECONNREFUSED) }
	cases := map[string]func(uri string) error{
		"one op over both": func(uri string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: benignCauses{[]error{refused(), hiddenURL(uri)}}}
		},
		"op over the lookup, joined with a refused op": func(uri string) error {
			return errors.Join(
				&net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: hiddenURL(uri)},
				&net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: refused()},
			)
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
			c.dialAMQP = func(uri string, _ amqp.Config) (*amqp.Connection, error) { return nil, build(uri) }
			_, err := c.dial(t.Context())
			if err == nil {
				t.Fatal("dial succeeded")
			}
			assertNoToken(t, err, tok, tokenForms(tok), &logs)
			if !errors.Is(err, syscall.ECONNREFUSED) {
				t.Errorf("errors.Is(ECONNREFUSED) lost: %v", err)
			}
			for _, e := range walkErrors(err) {
				if _, isDNS := e.(*net.DNSError); isDNS { //nolint:errorlint // inspecting each node of the graph
					t.Errorf("the lookup error over the URI was kept: %v", e)
				}
			}
		})
	}
}

// openTestConn returns a client connection to a local listener.
func openTestConn(t *testing.T) net.Conn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// Errors the standard library returns on the dial and handshake path keep
// their classification: a refused, cancelled or timed-out dial, a read that
// timed out or hit a closed connection, a cancelled lookup.
func TestRealDialErrorsKeepTheirClassification(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancel2 := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel2()

	var d net.Dialer
	cases := map[string]struct {
		dial func() error
		is   error
	}{
		"refused":   {func() error { _, e := d.DialContext(t.Context(), "tcp", closedAddr); return e }, syscall.ECONNREFUSED},
		"cancelled": {func() error { _, e := d.DialContext(cancelled, "tcp", closedAddr); return e }, context.Canceled},
		"timed out": {func() error { _, e := d.DialContext(expired, "tcp", closedAddr); return e }, context.DeadlineExceeded},
		"read timed out": {func() error {
			conn := openTestConn(t)
			_ = conn.SetReadDeadline(time.Now().Add(-time.Second))
			_, e := conn.Read(make([]byte, 1))
			return e
		}, os.ErrDeadlineExceeded},
		"read on a closed connection": {func() error {
			conn := openTestConn(t)
			_ = conn.Close()
			_, e := conn.Read(make([]byte, 1))
			return e
		}, net.ErrClosed},
		"lookup cancelled": {func() error {
			return &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "operation was canceled", Name: "mq.example.invalid", UnwrapErr: context.Canceled}}
		}, context.Canceled},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			raw := tc.dial()
			if raw == nil {
				t.Fatal("dial succeeded")
			}
			err := newSafeError(raw, "dummyAAAABBBB")
			var op *net.OpError
			if !errors.As(err, &op) {
				t.Errorf("errors.As(*net.OpError) lost for %#v: %v", raw, err)
			}
			if !errors.Is(err, tc.is) {
				t.Errorf("errors.Is(%v) lost for %#v: %v", tc.is, raw, err)
			}
		})
	}
}

// A reason is one bounded line: it cannot forge a log line or smuggle control
// characters.
func TestBrokerReasonIsOneBoundedLine(t *testing.T) {
	cases := []struct {
		name, tok, reason string
		exact             bool // long enough to be cut: exactly reasonMaxLen bytes
	}{
		{"control characters", "dummyAAAA", "refused\nlevel=ERROR msg=forged\r\x00\x1b[31m" + strings.Repeat("x", 1000), true},
		{"just over the bound", "dummyAAAA", strings.Repeat("x", reasonMaxLen+1), true},
		{"multi-byte runes at the cut", "dummyAAAA", strings.Repeat("é", 400), false},
		// every escaped echo of a short token grows from 6 to 10 bytes when
		// the escaped reason is redacted again
		{"second redaction expands", `Xy\nZw`, strings.Repeat("Xy\nZw ", 60), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: tc.reason}, tc.tok)
			var be *sdkerr.BrokerError
			if !errors.As(err, &be) {
				t.Fatal("no BrokerError")
			}
			if be.Reason == "" {
				t.Fatalf("the reason was dropped: %v", err)
			}
			for _, text := range []string{err.Error(), be.Reason, be.Error()} {
				if strings.ContainsAny(text, "\n\r\x00\x1b") {
					t.Errorf("control character in %q", text)
				}
			}
			if len(be.Reason) > reasonMaxLen || (tc.exact && len(be.Reason) != reasonMaxLen) {
				t.Errorf("len(Reason) = %d, want %s%d", len(be.Reason), map[bool]string{true: "", false: "<= "}[tc.exact], reasonMaxLen)
			}
			if !utf8.ValidString(be.Reason) {
				t.Errorf("the cut split a rune: %q", be.Reason)
			}
			if prefix := fmt.Sprintf("gosdk: broker error (code %d): ", amqp.AccessRefused); len(be.Error()) > len(prefix)+reasonMaxLen {
				t.Errorf("len(Error()) = %d", len(be.Error()))
			}
		})
	}
	be := new(sdkerr.BrokerError)
	_ = errors.As(newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: cases[0].reason}, "dummyAAAA"), &be)
	if !strings.Contains(be.Reason, `\n`) {
		t.Errorf("the newline is not escaped: %q", be.Reason)
	}
}

// The cut adds an ellipsis; with the text before it, that can form a token
// that ends in one. Such a reason is not used.
func TestCuttingTheReasonDoesNotFormTheToken(t *testing.T) {
	const tok = "xxx…"
	err := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: strings.Repeat("x", 1000)}, tok)
	var be *sdkerr.BrokerError
	if !errors.As(err, &be) || be.Code != amqp.AccessRefused {
		t.Fatalf("no BrokerError with the code: %v", err)
	}
	for _, text := range []string{be.Reason, be.Error(), err.Error()} {
		if strings.Contains(text, tok) {
			t.Errorf("%q contains the token", text)
		}
	}
}

// Escaping the reason must not write the token: a token holding a literal
// backslash sequence is recreated when the broker's text holds the character
// that sequence stands for. Short tokens, so no 8-byte piece catches it first.
func TestEscapingTheReasonDoesNotRecreateTheToken(t *testing.T) {
	cases := map[string]string{
		`Xy\nZw`:     "user Xy\nZw refused",
		`Xy\tZw`:     "user Xy\tZw refused",
		`Xy\x00Zw`:   "user Xy\x00Zw refused",
		`Xy\"Zw`:     "user Xy\"Zw refused",
		`Xy\\Zw`:     "user Xy\\Zw refused",
		`Xy\u200bZw`: "user Xy\u200bZw refused",
	}
	for tok, reason := range cases {
		t.Run(tok, func(t *testing.T) {
			if strings.Contains(reason, tok) {
				t.Fatalf("fixture: the reason already holds the token")
			}
			err := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: reason}, tok)
			var be *sdkerr.BrokerError
			if !errors.As(err, &be) || be.Code != amqp.AccessRefused {
				t.Fatalf("no BrokerError with the code: %v", err)
			}
			for _, text := range []string{be.Reason, be.Error(), err.Error()} {
				for _, form := range tokenForms(tok) {
					if strings.Contains(text, form) {
						t.Errorf("%q contains %q", text, form)
					}
				}
			}
		})
	}
}

// The replacement itself can form the token again when the token overlaps the
// placeholder; such a text is not used.
func TestRedactionDoesNotFormTheTokenAgain(t *testing.T) {
	const tok = "]]"
	if got, ok := redactText("user ]]] refused", tok); ok && strings.Contains(got, tok) {
		t.Errorf("redactText = %q, ok", got)
	}
	err := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: "user ]]] refused"}, tok)
	var be *sdkerr.BrokerError
	if !errors.As(err, &be) || strings.Contains(be.Reason, tok) || strings.Contains(err.Error(), tok) {
		t.Errorf("err = %q, reason = %q", err, be.Reason)
	}
}

// reconnectLoop, run for real: the Disconnected event and the log line carry
// the redacted error. The log is checked on its decoded records, so neither
// the fixture's own quoting nor the handler's escaping can hide the token; one
// fixture carries the token unquoted.
func TestReconnectLoopReportsARedactedDisconnect(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	reasons := map[string]string{
		"raw":    "closed for user " + tok,
		"quoted": "closed for user " + strconv.Quote(tok),
	}
	for name, reason := range reasons {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
			hostile := &amqp.Error{Code: amqp.ConnectionForced, Server: true, Reason: reason}
			c.notifyClose = func(_ *amqp.Connection, ch chan *amqp.Error) chan *amqp.Error {
				ch <- hostile
				return ch
			}
			c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) { return nil, errors.New("down") }
			events := make(chan Event, 8)
			c.SetEventEmitter(func(e Event) { events <- e })

			ctx, cancel := context.WithCancel(t.Context())
			c.wg.Add(1)
			done := make(chan struct{})
			go func() { c.reconnectLoop(ctx, &amqp.Connection{}); close(done) }()
			var disconnected Event
			select {
			case e := <-events:
				disconnected = e
			case <-time.After(5 * time.Second):
				t.Fatal("no event")
			}
			cancel()
			<-done
			if disconnected.Kind != EventDisconnected || disconnected.Err == nil {
				t.Fatalf("first event = %+v, want Disconnected with an error", disconnected)
			}
			var lost map[string]any
			for line := range bytes.Lines(logs.Bytes()) {
				var rec map[string]any
				if err := json.Unmarshal(line, &rec); err == nil && strings.Contains(fmt.Sprint(rec["msg"]), "connection lost") {
					lost = rec
				}
			}
			if lost == nil {
				t.Fatalf("the loss was not logged: %s", logs.String())
			}
			if v, _ := lost["error"].(string); !strings.Contains(v, "closed for user") || !strings.Contains(v, "[REDACTED]") {
				t.Errorf("the logged error is not the redacted reason: %q", v)
			}
			assertNoToken(t, disconnected.Err, tok, tokenForms(tok), &logs)
			var be *sdkerr.BrokerError
			if !errors.As(disconnected.Err, &be) || be.Code != amqp.ConnectionForced || !be.Server {
				t.Errorf("the reply code is lost: %v", disconnected.Err)
			}
		})
	}
}

type failingChannel struct {
	brokerChannel
	qosErr, declareErr, bindErr, consumeErr error
}

func (f failingChannel) QueueBind(string, string, string, bool, amqp.Table) error { return f.bindErr }
func (f failingChannel) Consume(string, string, bool, bool, bool, bool, amqp.Table) (<-chan amqp.Delivery, error) {
	return nil, f.consumeErr
}

func (f failingChannel) QueueDelete(string, bool, bool, bool) (int, error) { return 0, nil }
func (f failingChannel) Close() error                                      { return nil }
func (f failingChannel) Qos(int, int, bool) error                          { return f.qosErr }
func (f failingChannel) QueueDeclare(string, bool, bool, bool, bool, amqp.Table) (amqp.Queue, error) {
	return amqp.Queue{Name: "q"}, f.declareErr
}

// Every CreateChannel error branch (the failed open and each failed setup RPC:
// qos, declare, bind, consume) is redacted.
func TestCreateChannelErrorsAreRedacted(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	hostile := func() error {
		return &amqp.Error{Code: amqp.AccessRefused, Reason: "refused for " + strconv.Quote(tok)}
	}
	cases := map[string]func(c *Client){
		"open": func(c *Client) {
			c.openChannel = func(*amqp.Connection) (brokerChannel, error) { return nil, hostile() }
		},
		"qos": func(c *Client) {
			c.openChannel = func(*amqp.Connection) (brokerChannel, error) { return failingChannel{qosErr: hostile()}, nil }
		},
		"declare": func(c *Client) {
			c.openChannel = func(*amqp.Connection) (brokerChannel, error) { return failingChannel{declareErr: hostile()}, nil }
		},
		"bind": func(c *Client) {
			c.openChannel = func(*amqp.Connection) (brokerChannel, error) { return failingChannel{bindErr: hostile()}, nil }
		},
		"consume": func(c *Client) {
			c.openChannel = func(*amqp.Connection) (brokerChannel, error) { return failingChannel{consumeErr: hostile()}, nil }
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
			c.conn.Store(&amqp.Connection{})
			t.Cleanup(func() { // ends the cleanup worker a failed setup starts
				c.conn.Store(nil)
				if err := c.Close(context.Background()); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			setup(c)
			_, _, err := c.CreateChannel(t.Context(), []string{"k"}, "ex", 5)
			if err == nil {
				t.Fatal("CreateChannel succeeded")
			}
			assertNoToken(t, err, tok, tokenForms(tok), &logs)
			var be *sdkerr.BrokerError
			if !errors.As(err, &be) || be.Code != amqp.AccessRefused {
				t.Errorf("the reply code is lost: %v", err)
			}
		})
	}
}

// A non-AMQP dial failure that carries the URI (url.Error quotes it) is rebuilt
// without the url.Error.
func TestDialFailureCarryingTheURIIsRedacted(t *testing.T) {
	for _, tok := range []string{`dummyAAAA/BBBBsecretpart+x`, `dummy"AAAA\BBBB@secret%part+x/y`} {
		var logs bytes.Buffer
		c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
		c.dialAMQP = func(u string, _ amqp.Config) (*amqp.Connection, error) {
			return nil, &url.Error{Op: "parse", URL: u, Err: errors.New("invalid port")}
		}
		_, err := c.dial(t.Context())
		if err == nil || !strings.Contains(err.Error(), "invalid port") {
			t.Fatalf("err = %v, want the cause text kept", err)
		}
		assertNoToken(t, err, tok, tokenForms(tok), &logs)
	}
}

// A partial echo of an encoded form of the token (a clipped percent-encoded
// or Go-quoted credential) holds no 8-byte piece of the raw token, yet it is
// a piece of the token: the reason is dropped, the code stays.
func TestPartialEchoOfAnEncodedFormIsDropped(t *testing.T) {
	const tok = `dummy"AAAA\BBBB@secret%part+x`
	rawPieces := leakPieces([]string{tok})
	for _, form := range tokenForms(tok)[1:] {
		// the longest clipped piece of the form (first and last byte cut
		// off), at least 12 bytes, that holds no 8-byte piece of the raw token
		piece := ""
		for i := 1; i < len(form); i++ {
			for j := len(form) - 1; j >= i+12 && j-i > len(piece); j-- {
				if !slices.ContainsFunc(rawPieces, func(p string) bool { return strings.Contains(form[i:j], p) }) {
					piece = form[i:j]
					break
				}
			}
		}
		if piece == "" {
			t.Fatalf("no piece of %q without the raw token", form)
		}
		t.Run(piece, func(t *testing.T) {
			var logs bytes.Buffer
			c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, newJSONLogger(&logs))
			c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) {
				return nil, &amqp.Error{Code: amqp.AccessRefused, Reason: "ACCESS_REFUSED - user '" + piece + "'"}
			}
			_, err := c.dial(t.Context())
			var be *sdkerr.BrokerError
			if !errors.As(err, &be) || be.Code != amqp.AccessRefused || be.Reason != "" {
				t.Errorf("BrokerError = %+v, want the code and no reason", be)
			}
			assertNoToken(t, err, tok, tokenForms(tok), &logs)
		})
	}
}

// The fixed text that replaces a withheld reason or message must not itself
// hold a piece of the token: a token can share 8 bytes with any fixed text.
func TestWithheldTextDoesNotFormAPieceOfTheToken(t *testing.T) {
	tokens := []string{
		"withheldXYZ",
		"XYZthe access token",
		"XYZdetails not shown, reason withheld",
		"XYZ(details withheld",
	}
	for _, tok := range tokens {
		inputs := map[string]error{
			"reason":         &amqp.Error{Code: amqp.AccessRefused, Reason: "user " + tok[:8]},
			"plain text":     errors.New("failure near " + tok[:8]),
			"around a reply": fmt.Errorf("near %s: %w", tok[:8], &amqp.Error{Code: amqp.AccessRefused, Reason: "refused"}),
		}
		for name, in := range inputs {
			t.Run(tok+"/"+name, func(t *testing.T) {
				err := newSafeError(in, tok)
				if err.Error() == "" {
					t.Error("empty text")
				}
				assertNoToken(t, err, tok, tokenForms(tok), &bytes.Buffer{})
				var be *sdkerr.BrokerError
				if name != "plain text" && (!errors.As(err, &be) || be.Code != amqp.AccessRefused) {
					t.Errorf("the code is lost: %v", err)
				}
			})
		}
	}
}

// When every fixed text holds the token, the last resort is a text too short
// to hold a piece of it.
func TestNeutralTextLastResort(t *testing.T) {
	if got := neutralText("dummyAAAA", "x dummyAAAA", "dummyAAAA y"); got != "-" {
		t.Errorf("got %q, want -", got)
	}
	if got := neutralText("-", "a-b"); got != "?" {
		t.Errorf("got %q, want ?", got)
	}
	if got := neutralText("dummyAAAA", "fine", "other"); got != "fine" {
		t.Errorf("got %q, want the first clean text", got)
	}
}

// The partial-echo rule: an interior 8-byte piece of the token drops the reason
// text, 7 bytes do not, and the reply code and a fixed text survive.
func TestPartialEchoBoundary(t *testing.T) {
	const tok = "QwertyUiopAsdfGhjkl"
	dropped := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: "user x yUiopAsd y"}, tok)
	var be *sdkerr.BrokerError
	if !errors.As(dropped, &be) || be.Code != amqp.AccessRefused || be.Reason != "" {
		t.Errorf("8-byte fragment: BrokerError = %+v, want the code and no reason", be)
	}
	if !strings.Contains(dropped.Error(), "403") || !strings.Contains(dropped.Error(), "withheld") || strings.Contains(dropped.Error(), "yUiopAs") {
		t.Errorf("8-byte fragment: text = %q", dropped.Error())
	}
	kept := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: "user x yUiopAs y"}, tok)
	if !strings.Contains(kept.Error(), "yUiopAs") {
		t.Errorf("7-byte fragment was dropped: %q", kept.Error())
	}
	// a partial echo outside a broker reply leaves a fixed text, not an empty one
	other := newSafeError(errors.New("failure near yUiopAsd"), tok)
	if other.Error() == "" || strings.Contains(other.Error(), "yUiopAsd") {
		t.Errorf("text = %q", other.Error())
	}
}

// A token short enough to appear in the fixed text of a broker error (its prefix, its
// code) is kept out of that text too: the *BrokerError a caller reaches with errors.As
// says nothing of the token, as the error around it does not, and keeps the code.
func TestBrokerErrorTextHoldsNoShortToken(t *testing.T) {
	for _, tok := range []string{"g", "gosdk", "D", "e", "403", "gosdk: broker error (code 403)"} {
		for name, reason := range map[string]string{"clean reason": "refused", "reason with the token": "user " + tok} {
			t.Run(tok+"/"+name, func(t *testing.T) {
				err := newSafeError(&amqp.Error{Code: amqp.AccessRefused, Reason: reason, Server: true}, tok)
				var be *sdkerr.BrokerError
				if !errors.As(err, &be) || be.Code != amqp.AccessRefused || !be.Server {
					t.Fatalf("the reply is not reachable as *BrokerError: %v", err)
				}
				for _, e := range walkErrors(err) {
					if text := e.Error(); text == "" || strings.Contains(text, tok) {
						t.Errorf("%T text %q: empty, or holds the token %q", e, text, tok)
					}
				}
			})
		}
	}
}
