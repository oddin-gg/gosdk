package api

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v5"
)

// retryAfterNow is the fixed clock of the parsing tests: a whole second, a
// Thursday, so that the expected waits are exact.
var retryAfterNow = time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	now := retryAfterNow
	unix := now.Unix()
	year := int64(365 * 24 * 60 * 60)
	if year != 31_536_000 {
		t.Fatalf("a year is %d seconds, the rule says 31536000", year)
	}
	tests := []struct {
		name   string
		value  string
		want   time.Duration
		wantOK bool
	}{
		// The API's form: the Unix time in seconds the request may be repeated.
		{"unix time ahead", strconv.FormatInt(unix+7, 10), 7 * time.Second, true},
		{"unix time in the past", strconv.FormatInt(unix-30, 10), 0, true},
		{"unix time now", strconv.FormatInt(unix, 10), 0, true},
		{"zero, the request is allowed", "0", 0, true},
		{"spaces around are trimmed", " " + strconv.FormatInt(unix+7, 10) + " ", 7 * time.Second, true},
		// The boundary between seconds to wait and a Unix time.
		{"exactly one year is seconds to wait", "31536000", 31_536_000 * time.Second, true},
		{"one second less is seconds to wait", "31535999", 31_535_999 * time.Second, true},
		{"one second more is a Unix time, long past", "31536001", 0, true},
		{"seconds to wait", "120", 2 * time.Minute, true},
		// Beyond what a time can hold: the longest wait, which fails the call.
		{"beyond a duration", strconv.FormatInt(math.MaxInt64, 10), math.MaxInt64, true},
		{"overflowing a number", "99999999999999999999", 0, false},
		// Not readable: the backoff decides.
		{"negative", "-1", 0, false},
		{"negative unix time", "-1796000003", 0, false},
		{"fraction", "1.5", 0, false},
		{"garbage", "soon", 0, false},
		{"empty", "", 0, false},
		{"blank", "   ", 0, false},
		// An HTTP date.
		{"date ahead", now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second, true},
		{"date in the past", now.Add(-time.Hour).Format(http.TimeFormat), 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseRetryAfter(tc.value, now)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("parseRetryAfter(%q) = %v, %v; want %v, %v", tc.value, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// The wait is counted from the moment of the clock, not from its whole second.
func TestParseRetryAfterCountsFromTheSubSecond(t *testing.T) {
	t.Parallel()
	now := retryAfterNow.Add(400 * time.Millisecond)
	got, ok := parseRetryAfter(strconv.FormatInt(retryAfterNow.Unix()+7, 10), now)
	if !ok || got != 6600*time.Millisecond {
		t.Fatalf("a Unix time 7 s after the second, read at .4 s: wait = %v, %v; want 6.6s", got, ok)
	}
	// a time within the fraction of the second already passed is no wait
	got, ok = parseRetryAfter(strconv.FormatInt(retryAfterNow.Unix()+1, 10), retryAfterNow.Add(1500*time.Millisecond))
	if !ok || got != 0 {
		t.Fatalf("a Unix time already passed by the fraction: wait = %v, %v; want none", got, ok)
	}
}

// A clock that is behind makes a Unix time look further away than it is, and
// one that is ahead makes it look past: the first is bounded by the time the
// call has left, the second adds no wait.
func TestParseRetryAfterWrongClock(t *testing.T) {
	t.Parallel()
	moment := retryAfterNow.Unix() + 5
	behind, _ := parseRetryAfter(strconv.FormatInt(moment, 10), retryAfterNow.Add(-6*time.Hour))
	if behind != 6*time.Hour+5*time.Second {
		t.Fatalf("a clock 6 h behind: wait = %v", behind)
	}
	ahead, ok := parseRetryAfter(strconv.FormatInt(moment, 10), retryAfterNow.Add(6*time.Hour))
	if !ok || ahead != 0 {
		t.Fatalf("a clock 6 h ahead: wait = %v, %v; want none", ahead, ok)
	}
}

// constantBackOff returns a fixed delay, so the tests see the max rule.
type constantBackOff time.Duration

func (c constantBackOff) NextBackOff() time.Duration { return time.Duration(c) }
func (c constantBackOff) Reset()                     {}

func TestRetryAfterBackOff(t *testing.T) {
	t.Parallel()
	b := &retryAfterBackOff{BackOff: constantBackOff(time.Second)}

	b.asked = 10 * time.Second
	if got := b.NextBackOff(); got != 10*time.Second {
		t.Fatalf("a wait longer than the backoff is taken: got %v", got)
	}
	if got := b.NextBackOff(); got != time.Second {
		t.Fatalf("the ask is used once: got %v", got)
	}
	b.asked = 100 * time.Millisecond
	if got := b.NextBackOff(); got != time.Second {
		t.Fatalf("a wait shorter than the backoff is not taken: got %v", got)
	}
	b.asked = time.Hour
	b.Reset()
	if got := b.NextBackOff(); got != time.Second {
		t.Fatalf("Reset forgets the ask: got %v", got)
	}
	stopped := &retryAfterBackOff{BackOff: stopBackOff{}, asked: time.Hour}
	if got := stopped.NextBackOff(); got != backoff.Stop {
		t.Fatalf("a stopped backoff stays stopped: got %v", got)
	}
}

type stopBackOff struct{}

func (stopBackOff) NextBackOff() time.Duration { return backoff.Stop }
func (stopBackOff) Reset()                     {}

func TestTimeLeft(t *testing.T) {
	t.Parallel()
	begun := retryAfterNow

	deadline, cancel := context.WithDeadline(context.Background(), begun.Add(2*time.Second))
	defer cancel()
	if got := timeLeft(deadline, begun, begun.Add(500*time.Millisecond)); got != 1500*time.Millisecond {
		t.Fatalf("the context deadline bounds the call: left %v", got)
	}
	if got := timeLeft(context.Background(), begun, begun.Add(time.Minute)); got != retryBudget-time.Minute {
		t.Fatalf("without a deadline the retry budget does: left %v", got)
	}
	far, cancelFar := context.WithDeadline(context.Background(), begun.Add(24*time.Hour))
	defer cancelFar()
	if got := timeLeft(far, begun, begun); got != retryBudget {
		t.Fatalf("a deadline beyond the budget does not extend it: left %v", got)
	}
}

const tooManyBody = `<response response_code="TOO_MANY_REQUESTS"><action>retry</action><message>slow down</message></response>`

// rateLimitedOnce serves one 429 with the given Retry-After, then a success,
// and records when each request arrived.
func rateLimitedOnce(t *testing.T, retryAfter func() string) (*httptest.Server, *[2]atomic.Int64, *atomic.Int32) {
	t.Helper()
	var (
		arrived  [2]atomic.Int64
		attempts atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			arrived[n-1].Store(time.Now().UnixNano())
		}
		if n == 1 {
			w.Header().Set("Retry-After", retryAfter())
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, tooManyBody)
			return
		}
		_, _ = io.WriteString(w, `<producers response_code="OK"/>`)
	}))
	t.Cleanup(srv.Close)
	return srv, &arrived, &attempts
}

// The API's form, a Unix time a moment ahead, is waited for: the retry comes
// after the time it names, not after the half second of the backoff.
func TestClient_RetryAfterUnixTimeAheadIsWaitedFor(t *testing.T) {
	t.Parallel()
	srv, arrived, attempts := rateLimitedOnce(t, func() string {
		return strconv.FormatInt(time.Now().Unix()+3, 10)
	})
	c := newTestClient(t, srv)
	if _, err := c.FetchProducers(t.Context()); err != nil {
		t.Fatalf("expected success after the wait: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	// The time is whole seconds, three ahead of the request's second: at
	// least two seconds from the moment the 429 was sent.
	gap := time.Duration(arrived[1].Load() - arrived[0].Load())
	if gap < 1900*time.Millisecond {
		t.Fatalf("retried after %v, want the 2-3 s the header asks for", gap)
	}
}

// A time in the past and 0 add no wait: the backoff alone paces the retry.
func TestClient_RetryAfterPastAndZeroLeaveTheBackoffAlone(t *testing.T) {
	t.Parallel()
	for name, header := range map[string]func() string{
		"unix time in the past": func() string { return strconv.FormatInt(time.Now().Unix()-60, 10) },
		"zero":                  func() string { return "0" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, arrived, attempts := rateLimitedOnce(t, header)
			c := newTestClient(t, srv)
			if _, err := c.FetchProducers(t.Context()); err != nil {
				t.Fatalf("expected success: %v", err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
			gap := time.Duration(arrived[1].Load() - arrived[0].Load())
			// The behaviour guarded against waits a minute or more; 5 s tells
			// the two apart with room for a loaded runner.
			if gap > 5*time.Second {
				t.Fatalf("retried after %v, want the backoff's half second", gap)
			}
		})
	}
}

// A wait longer than the time the call has left ends it at once, with the 429
// as the cause, after one attempt.
func TestClient_RetryAfterBeyondTheDeadlineFailsTheCall(t *testing.T) {
	t.Parallel()
	srv, _, attempts := rateLimitedOnce(t, func() string {
		return strconv.FormatInt(time.Now().Unix()+300, 10)
	})
	c := newTestClient(t, srv)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	started := time.Now()
	_, err := c.FetchProducers(ctx)
	if err == nil {
		t.Fatal("expected the call to fail")
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("the call took %v, want it to fail at once", took)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("the 429 is not the cause: %v", err)
	}
}

// A caller that cancels while the 429 is being read ends the call with its
// cancellation, not with the 429 that an oversized Retry-After would make final.
func TestClient_CancellationWhileReadingA429IsNotMaskedByRetryAfter(t *testing.T) {
	t.Parallel()
	err := cancelWhileReadingA429(t, 3)
	// A further attempt is still due, so the 429 is not the final error: the
	// call ends with the cancellation alone. Without the ctx.Err() check the
	// oversized Retry-After would make the 429 final first.
	var apiErr *Error
	if errors.As(err, &apiErr) {
		t.Fatalf("the 429 is in the final error of a cancelled caller: %v", err)
	}
}

// The same on the last attempt: backoff/v5 checks the attempt limit before the
// cancellation, so the call must return the context's error itself.
func TestClient_CancellationWhileReadingTheLast429Attempt(t *testing.T) {
	t.Parallel()
	_ = cancelWhileReadingA429(t, 1)
}

// firstReadTransport signals when the client first reads a response body, that
// is when it is inside the 429 branch waiting for the rest of the body.
type firstReadTransport struct {
	base http.RoundTripper
	read chan struct{}
	once sync.Once
}

func (f *firstReadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := f.base.RoundTrip(r)
	if err == nil {
		resp.Body = &firstReadBody{ReadCloser: resp.Body, f: f}
	}
	return resp, err
}

type firstReadBody struct {
	io.ReadCloser
	f *firstReadTransport
}

func (b *firstReadBody) Read(p []byte) (int, error) {
	b.f.once.Do(func() { close(b.f.read) })
	return b.ReadCloser.Read(p)
}

func cancelWhileReadingA429(t *testing.T, attempts int) error {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", strconv.FormatInt(time.Now().Unix()+300, 10))
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		<-release // the body is never finished
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	c := newTestClient(t, srv)
	c.maxAttempts = attempts
	tr := &firstReadTransport{base: c.httpClient.Transport, read: make(chan struct{})}
	c.httpClient.Transport = tr

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	go func() {
		// the client has the 429's headers and waits for its body
		<-tr.read
		cancel()
	}()
	_, err := c.FetchProducers(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancellation is lost: %v", err)
	}
	return err
}
