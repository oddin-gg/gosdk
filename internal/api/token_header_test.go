package api

import (
	"bytes"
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
			if len(events) != 1 {
				t.Errorf("events = %d, want exactly one attempt", len(events))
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
