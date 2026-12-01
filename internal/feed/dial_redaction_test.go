package feed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"testing"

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
				c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, log.New(slog.New(slog.NewTextHandler(&logs, nil))))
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
	c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, log.New(slog.New(slog.NewTextHandler(&logs, nil))))
	err := c.safeError(&amqp.Error{Code: amqp.ConnectionForced, Reason: "closed for user " + strconv.Quote(tok), Server: true})
	assertNoToken(t, err, tok, tokenForms(tok), &logs)
	var be *sdkerr.BrokerError
	if !errors.As(err, &be) || be.Code != amqp.ConnectionForced || !be.Server {
		t.Errorf("the reply code is not reachable as *BrokerError: %v", err)
	}
}

// The sentinels callers branch on survive; a cancelled dial stays cancelled.
func TestSafeErrorKeepsSentinels(t *testing.T) {
	c := NewClient(dialTestConfig{token: "dummyAAAA"}, dialTestProbe{}, log.New(slog.New(slog.NewTextHandler(io.Discard, nil))))
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, amqp.ErrClosed, ErrAlreadyClosed} {
		if got := c.safeError(fmt.Errorf("wrapped: %w", sentinel)); !errors.Is(got, sentinel) {
			t.Errorf("errors.Is(%v) lost: %v", sentinel, got)
		}
	}
}

func assertNoToken(t *testing.T, err error, tok string, forms []string, logs *bytes.Buffer) {
	t.Helper()
	slog.New(slog.NewTextHandler(logs, nil)).Error("x", "err", err)
	slog.New(slog.NewJSONHandler(logs, nil)).Error("x", "err", err)
	texts := []string{
		err.Error(),
		fmt.Sprintf("%v|%+v|%#v|%s|%q", err, err, err, err, err),
		fmt.Sprintf("%v", fmt.Errorf("wrapped: %w", err)),
		logs.String(),
	}
	// every error reachable through the chain, and its fields
	for e := err; e != nil; {
		texts = append(texts, e.Error(), fmt.Sprintf("%#v %+v", e, e))
		var ae *amqp.Error
		if errors.As(e, &ae) && ae != amqp.ErrClosed {
			t.Errorf("an *amqp.Error is still reachable: %#v", ae)
			texts = append(texts, ae.Reason)
		}
		var be *sdkerr.BrokerError
		if errors.As(e, &be) {
			texts = append(texts, be.Reason, be.Error())
		}
		e = errors.Unwrap(e)
	}
	// slog writes quote and escape their own way: check the JSON-decoded form too
	for _, text := range texts {
		for _, form := range append(forms, tok[:8]) {
			if strings.Contains(text, form) {
				t.Errorf("output contains %q: %s", form, text)
			}
		}
	}
}
