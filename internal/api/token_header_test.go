package api

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A token with a character forbidden in HTTP headers (dummy value only).
// The request must fail without the token in the error, the logs or the API event.
func TestInvalidHeaderTokenNeverAppearsInErrorsLogsOrEvents(t *testing.T) {
	for name, tok := range map[string]string{
		"newline":         "dummyAAAA\nBBBBsecretpart",
		"carriage return": "dummyAAAA\rBBBBsecretpart",
		"nul":             "dummyAAAA\x00BBBBsecretpart",
		"del":             "dummyAAAA\x7fBBBBsecretpart",
		// accepted by net/http, refused by the SDK's stricter rule
		"space":     "dummyAAAA BBBBsecretpart",
		"tab":       "dummyAAAA\tBBBBsecretpart",
		"non-ASCII": "dummyAAAA\u00e9BBBBsecretpart",
	} {
		t.Run(name, func(t *testing.T) {
			var gotRequests int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotRequests++
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, `<producers response_code="OK"/>`)
			}))
			defer srv.Close()
			c := newTestClient(t, srv)
			c.cfg = &testConfig{apiURL: strings.TrimPrefix(srv.URL, "http://"), token: tok}
			var logs bytes.Buffer
			c.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			var events []APIEvent
			c.SetEventCapture(EventCapture{Emit: func(ev APIEvent) { events = append(events, ev) }, ResponseBody: true, BodyLimit: 1024})
			c.maxAttempts = 3

			_, err := c.FetchProducers(t.Context())
			if err == nil {
				t.Fatalf("a header-invalid token was sent: %d requests reached the server", gotRequests)
			}
			if strings.Contains(err.Error(), "gave up after 3") {
				t.Errorf("an invalid header was retried as retryable: %v", err)
			}
			if strings.Contains(strings.Join(strings.Fields(logs.String()), " "), "will retry") {
				t.Errorf("an invalid header was logged as a retry: %s", logs.String())
			}
			if gotRequests != 0 {
				t.Errorf("%d requests reached the server", gotRequests)
			}
			if len(events) != 0 {
				t.Errorf("events = %d, want none: nothing was sent", len(events))
			}
			if anyOpen(c.Breaker()) {
				t.Error("the failure opened a circuit breaker")
			}
			secrets := []string{tok, "BBBBsecretpart", "dummyAAAA"}
			check := func(where, text string) {
				for _, s := range secrets {
					if strings.Contains(text, s) {
						t.Errorf("%s contains the token (%q): %s", where, s, text)
					}
				}
			}
			check("error", err.Error())
			check("logs", logs.String())
			for i, ev := range events {
				text := ev.URL
				if ev.Err != nil {
					text += " " + ev.Err.Error()
				}
				check("event "+string(rune('0'+i)), text+" "+string(ev.Response))
			}
		})
	}
}

// The classification must never depend on error text: a transport error that
// merely says "invalid header field" (a proxy or server can influence such
// text) is an ordinary transport failure and is retried.
func TestTransportErrorTextDoesNotMakeAFailurePermanent(t *testing.T) {
	var calls int
	c := New(&testConfig{apiURL: "api.example.invalid", token: "dummyAAAA"})
	c.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("net/http: invalid header field value for \"X-Access-Token\"")
	})})
	c.maxAttempts = 3
	if _, err := c.FetchProducers(t.Context()); err == nil {
		t.Fatal("expected an error")
	}
	if calls != 3 {
		t.Errorf("attempts = %d, want 3: the text must not stop the retries", calls)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
