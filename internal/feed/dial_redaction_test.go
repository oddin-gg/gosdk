package feed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/internal/config"
	log "github.com/oddin-gg/gosdk/internal/log"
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

// A broker refusal can quote the user name, which is the access token. The
// error that leaves the SDK's dial must not carry it in any rendering, and
// the original error must stay reachable through errors.As.
func TestDialErrorNeverCarriesTheToken(t *testing.T) {
	const tok = "dummyAAAA/BBBBsecretpart+x"
	refusals := map[string]string{
		"plain":       "ACCESS_REFUSED - access to vhost '/v' refused for user '" + tok + "'",
		"url-encoded": "ACCESS_REFUSED - user 'dummyAAAA%2FBBBBsecretpart+x'",
	}
	for name, reason := range refusals {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := NewClient(dialTestConfig{token: tok}, dialTestProbe{}, log.New(slog.New(slog.NewTextHandler(&logs, nil))))
			c.dialAMQP = func(string, amqp.Config) (*amqp.Connection, error) {
				return nil, &amqp.Error{Code: amqp.AccessRefused, Reason: reason}
			}

			_, err := c.dial(t.Context())
			if err == nil {
				t.Fatal("dial succeeded")
			}
			var ae *amqp.Error
			if !errors.As(err, &ae) || ae.Code != amqp.AccessRefused {
				t.Errorf("errors.As lost the original *amqp.Error: %v", err)
			}
			slog.New(slog.NewTextHandler(&logs, nil)).Error("dial", "err", err)
			slog.New(slog.NewJSONHandler(&logs, nil)).Error("dial", "err", err)
			for _, text := range []string{
				err.Error(),
				fmt.Sprintf("%v|%+v|%#v|%s|%q", err, err, err, err, err),
				fmt.Sprintf("%v", fmt.Errorf("wrapped: %w", err)),
				logs.String(),
			} {
				for _, secret := range []string{tok, "BBBBsecretpart", "dummyAAAA"} {
					if strings.Contains(text, secret) {
						t.Errorf("output contains %q: %s", secret, text)
					}
				}
			}
			if !strings.Contains(err.Error(), "[REDACTED]") {
				t.Errorf("no placeholder in %q", err.Error())
			}
		})
	}
}
