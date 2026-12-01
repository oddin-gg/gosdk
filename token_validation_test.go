package gosdk

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/oddin-gg/gosdk/types"
)

// A token that cannot be an HTTP header value must be rejected by
// the configuration validation (ErrInvalidConfig), with no token text in the error.
func TestValidateConfigRejectsATokenThatIsNotVisibleASCII(t *testing.T) {
	for name, tok := range map[string]string{
		"newline":          "dummyAAAA\nBBBBsecretpart",
		"cr":               "dummyAAAA\rBBBBsecretpart",
		"nul":              "dummyAAAA\x00BBBBsecretpart",
		"del":              "dummyAAAA\x7fBBBBsecretpart",
		"space":            "dummyAAAA BBBBsecretpart",
		"tab":              "dummyAAAA\tBBBBsecretpart",
		"non-ASCII":        "dummyAAAA\u00e9BBBBsecretpart",
		"trailing newline": "dummyAAAABBBBsecretpart\n",
		"leading space":    " dummyAAAABBBBsecretpart",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := NewConfig(tok, types.IntegrationEnvironment)
			err := validateConfig(&cfg)
			if err == nil {
				t.Fatalf("validateConfig accepted the token")
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("error is not ErrInvalidConfig: %v", err)
			}
			if strings.Contains(err.Error(), "BBBBsecretpart") {
				t.Errorf("error leaks the token: %v", err)
			}
		})
	}
	// every formatting of the config stays redacted for such a token too
	cfg := NewConfig("dummyAAAA\nBBBBsecretpart", types.IntegrationEnvironment)
	for _, s := range []string{cfg.String(), fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg)} {
		if strings.Contains(s, "BBBBsecretpart") {
			t.Errorf("config rendering leaks the token: %s", s)
		}
	}
}

// The URL the feed client builds for the dial (same construction as
// internal/feed dial), with a header-invalid token, must give a dial error without the token.
func TestAMQPDialErrorDoesNotCarryTheToken(t *testing.T) {
	for _, tok := range []string{"dummyAAAA\nBBBBsecretpart", "dummyAAAA@BBBB:secretpart/x%zz", "dummyAAAA BBBBsecretpart\x00"} {
		u := url.URL{Scheme: "amqps", User: url.UserPassword(tok, ""), Host: "mq.example.invalid:5672"}
		_, err := amqp.DialConfig(u.String(), amqp.Config{
			Vhost: "/v",
			Dial:  func(network, addr string) (net.Conn, error) { return nil, errors.New("dial refused") },
		})
		if err == nil {
			t.Fatalf("dial succeeded?")
		}
		t.Logf("amqp error: %q", err.Error())
		if strings.Contains(err.Error(), "BBBB") || strings.Contains(err.Error(), "secretpart") {
			t.Errorf("amqp error leaks the token: %v", err)
		}
	}
}

// Visible ASCII tokens, including the punctuation real tokens use, stay valid.
func TestValidateConfigAcceptsVisibleASCIIToken(t *testing.T) {
	for _, tok := range []string{"dummyAAAA", "dummy-AAAA_BBBB.cc~+/=", "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"} {
		cfg := NewConfig(tok, types.IntegrationEnvironment)
		if err := validateConfig(&cfg); err != nil {
			t.Errorf("validateConfig(%q) = %v, want nil", tok, err)
		}
	}
}
