package api

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
)

// retryBudget is the longest a call keeps retrying when its context has no
// earlier deadline. It is backoff/v5's own default, named so that the wait a
// Retry-After asks for is measured against the same limit the retry loop
// enforces.
const retryBudget = backoff.DefaultMaxElapsedTime

// longestWait is the longest Retry-After number read as seconds to wait: a
// year. Unix times are above 1.7 billion and a wait of a year is 31.5 million,
// so the two cannot meet. Whatever a wrong guess costs, the call's time bounds
// it: a wait longer than the time left fails the call, and a time taken for
// past adds no wait.
const longestWait = 365 * 24 * time.Hour

// parseRetryAfter reads a Retry-After header value as the API sends it, or in
// either standard form. The API sends the Unix time in seconds at which the
// request may be repeated, and 0 when it is allowed. Three forms are read:
//
//   - a number of up to longestWait is the seconds to wait;
//   - a larger number is a Unix time in seconds, and the wait is the time
//     until it (a number beyond what a duration holds is the longest wait);
//   - an HTTP date, the wait being the time until it.
//
// A time that is not ahead of now, like 0, is no wait. The second result is
// false when the value is empty, negative, overflows or is neither a number
// nor a date; the caller then lets the backoff alone decide.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if number, err := strconv.ParseInt(value, 10, 64); err == nil {
		switch {
		case number < 0:
			return 0, false
		case number <= int64(longestWait/time.Second):
			return time.Duration(number) * time.Second, true
		}
		seconds := number - now.Unix()
		switch {
		case seconds <= 0:
			return 0, true
		case seconds > int64(math.MaxInt64/time.Second):
			return math.MaxInt64, true
		}
		wait := time.Duration(seconds)*time.Second - time.Duration(now.Nanosecond())
		return max(wait, 0), true
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return max(at.Sub(now), 0), true
}

// timeLeft is how long the call may still wait: until the earlier of its
// context's deadline and the retry budget counted from begun.
func timeLeft(ctx context.Context, begun, now time.Time) time.Duration {
	end := begun.Add(retryBudget)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	return end.Sub(now)
}

// retryAfterBackOff is the exponential backoff, except that when the attempt
// that just failed asked for a wait, the next delay is that wait if it is
// longer than the backoff's. The ask is set by the attempt and consumed by the
// next delay, so a later failure without one is paced by the backoff alone.
type retryAfterBackOff struct {
	backoff.BackOff
	asked time.Duration
}

func (b *retryAfterBackOff) NextBackOff() time.Duration {
	next := b.BackOff.NextBackOff()
	asked := b.asked
	b.asked = 0
	if next == backoff.Stop {
		return next
	}
	return max(next, asked)
}

func (b *retryAfterBackOff) Reset() {
	b.asked = 0
	b.BackOff.Reset()
}
