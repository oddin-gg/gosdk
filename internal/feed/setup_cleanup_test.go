package feed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// cleanupBroker plays the broker for the subscription setup: it tracks the
// queues that exist, and models that a channel the broker closed refuses
// every later call.
type cleanupBroker struct {
	mu       sync.Mutex
	next     int
	queues   map[string]bool
	deletes  chan string // one entry per queue actually removed
	channels []*cleanupChannel

	bindFailAt     int   // 1-based key index whose bind fails; 0 = none
	consumeErr     error // Consume fails with it
	closeOnFailure bool  // the broker closes the channel on the failing call
	blockBindAt    int   // 1-based key index whose bind parks on gate
	gate           chan struct{}
	deleteHang     chan struct{} // QueueDelete parks until closed, on any channel
	openFreshErr   error         // opening a channel after the first one fails
	declareEmpty   bool          // declare returns no error and no name

	freshDeleteErr error         // QueueDelete on a cleanup channel fails with it
	closeHangSetup chan struct{} // Close of the setup channel parks until closed
	closeHangFresh chan struct{} // Close of a cleanup channel parks until closed
	bindParked     chan struct{} // closed when the bind at blockBindAt is reached
	deleteCalls    int           // QueueDelete calls, on any channel
}

func newCleanupBroker() *cleanupBroker {
	return &cleanupBroker{queues: map[string]bool{}, deletes: make(chan string, 16)}
}

func (b *cleanupBroker) live() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for n, ok := range b.queues {
		if ok {
			out = append(out, n)
		}
	}
	return out
}

func (b *cleanupBroker) open(*amqp.Connection) (brokerChannel, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.channels) > 0 && b.openFreshErr != nil {
		return nil, b.openFreshErr
	}
	ch := &cleanupChannel{b: b, fresh: len(b.channels) > 0}
	b.channels = append(b.channels, ch)
	return ch, nil
}

type cleanupChannel struct {
	brokerChannel
	b      *cleanupBroker
	closed bool
	closes int // Close calls, which the broker's own closing does not count
	binds  int
	fresh  bool // opened for the cleanup, not the setup
}

func (c *cleanupChannel) guard() error {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if c.closed {
		return amqp.ErrClosed
	}
	return nil
}

func (c *cleanupChannel) fail(err error) error {
	if c.b.closeOnFailure {
		c.b.mu.Lock()
		c.closed = true
		c.b.mu.Unlock()
	}
	return err
}

func (c *cleanupChannel) Close() error {
	hang := c.b.closeHangSetup
	if c.fresh {
		hang = c.b.closeHangFresh
	}
	if hang != nil {
		<-hang
	}
	c.b.mu.Lock()
	c.closed = true
	c.closes++
	c.b.mu.Unlock()
	return nil
}
func (c *cleanupChannel) Qos(int, int, bool) error { return c.guard() }
func (c *cleanupChannel) QueueDeclare(string, bool, bool, bool, bool, amqp.Table) (amqp.Queue, error) {
	if err := c.guard(); err != nil {
		return amqp.Queue{}, err
	}
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if c.b.declareEmpty {
		return amqp.Queue{}, nil
	}
	c.b.next++
	name := fmt.Sprintf("amq.gen-%d", c.b.next)
	c.b.queues[name] = true
	return amqp.Queue{Name: name}, nil
}

func (c *cleanupChannel) QueueBind(string, string, string, bool, amqp.Table) error {
	if err := c.guard(); err != nil {
		return err
	}
	c.b.mu.Lock()
	c.binds++
	n := c.binds
	c.b.mu.Unlock()
	if c.b.blockBindAt == n {
		if c.b.bindParked != nil {
			close(c.b.bindParked)
		}
		<-c.b.gate
		if err := c.guard(); err != nil {
			return err
		}
		return c.fail(errors.New("bind refused"))
	}
	if c.b.bindFailAt == n {
		return c.fail(errors.New("bind refused"))
	}
	return nil
}

func (c *cleanupChannel) Consume(string, string, bool, bool, bool, bool, amqp.Table) (<-chan amqp.Delivery, error) {
	if err := c.guard(); err != nil {
		return nil, err
	}
	if c.b.consumeErr != nil {
		return nil, c.fail(c.b.consumeErr)
	}
	return make(chan amqp.Delivery), nil
}

func (c *cleanupChannel) QueueDelete(name string, _, _, _ bool) (int, error) {
	c.b.mu.Lock()
	c.b.deleteCalls++
	c.b.mu.Unlock()
	if c.fresh && c.b.freshDeleteErr != nil {
		return 0, c.b.freshDeleteErr
	}
	if c.b.deleteHang != nil {
		<-c.b.deleteHang
	}
	if err := c.guard(); err != nil {
		return 0, err
	}
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if c.b.queues[name] {
		c.b.queues[name] = false
		c.b.deletes <- name
	}
	return 0, nil
}

// logSink collects log output; each write is announced on wrote, so a test
// waits for the line it expects instead of sleeping. The warning of a failed
// cleanup is logged after the setup returned.
type logSink struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	wrote chan struct{}
}

func newLogSink() *logSink { return &logSink{wrote: make(chan struct{}, 64)} }

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.buf.Write(p)
	l.mu.Unlock()
	select {
	case l.wrote <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logSink) waitFor(t *testing.T, substr string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for !strings.Contains(l.String(), substr) {
		select {
		case <-l.wrote:
		case <-timeout:
			t.Fatalf("%q was never logged: %s", substr, l.String())
		}
	}
}

func cleanupClient(t *testing.T, b *cleanupBroker) (*Client, *logSink) {
	t.Helper()
	return cleanupClientToken(t, b, "tok")
}

func cleanupClientToken(t *testing.T, b *cleanupBroker, token string) (*Client, *logSink) {
	t.Helper()
	logs := newLogSink()
	c := NewClient(dialTestConfig{token: token}, dialTestProbe{}, newJSONLogger(logs))
	c.conn.Store(&amqp.Connection{})
	c.openChannel = b.open
	return c, logs
}

func noQueueLeft(t *testing.T, b *cleanupBroker) {
	t.Helper()
	if left := b.live(); len(left) != 0 {
		t.Fatalf("queues left on the broker after the failed setup: %v", left)
	}
}

// Every exit between the declare and the registered consumer leaves no queue,
// whether or not the broker closed the channel on the failure.
func TestFailedSetupDeletesTheDeclaredQueue(t *testing.T) {
	keys := []string{"k1", "k2", "k3"}
	cases := map[string]func(b *cleanupBroker){
		"bind on the first key": func(b *cleanupBroker) { b.bindFailAt = 1 },
		"bind on the last key":  func(b *cleanupBroker) { b.bindFailAt = 3 },
		"consume":               func(b *cleanupBroker) { b.consumeErr = errors.New("consume refused") },
	}
	for name, setup := range cases {
		for _, closed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/channel closed by broker=%v", name, closed), func(t *testing.T) {
				b := newCleanupBroker()
				b.closeOnFailure = closed
				setup(b)
				c, _ := cleanupClient(t, b)
				_, _, err := c.CreateChannel(t.Context(), keys, "ex", 5)
				if err == nil {
					t.Fatal("CreateChannel succeeded")
				}
				noQueueLeft(t, b)
			})
		}
	}
}

// A channel the broker closed mid-setup (the next call finds it closed)
// still ends with the queue deleted, through a fresh channel.
func TestChannelClosedMidSetupStillDeletesTheQueue(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 2
	b.closeOnFailure = true
	c, _ := cleanupClient(t, b)
	if _, _, err := c.CreateChannel(t.Context(), []string{"a", "b"}, "ex", 0); err == nil {
		t.Fatal("CreateChannel succeeded")
	}
	noQueueLeft(t, b)
	b.mu.Lock()
	n := len(b.channels)
	b.mu.Unlock()
	if n < 2 {
		t.Errorf("channels opened = %d, want a fresh cleanup channel", n)
	}
}

// The caller's ctx ends while the setup is parked between steps: the call
// returns at once with the ctx's own error, and the abandoned setup still
// removes its queue. The "timeout" case is never cancelled: only its
// deadline ends the wait.
func TestCancelledSetupDeletesTheDeclaredQueue(t *testing.T) {
	cases := map[string]struct {
		mk   func() (context.Context, context.CancelFunc)
		want error
	}{
		"cancel": {func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, context.Canceled},
		"timeout": {func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}, context.DeadlineExceeded},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := newCleanupBroker()
			b.blockBindAt = 2
			b.gate = make(chan struct{})
			b.bindParked = make(chan struct{})
			c, _ := cleanupClient(t, b)
			ctx, cancel := tc.mk()
			defer cancel()
			if name == "cancel" {
				go func() {
					<-b.bindParked // cancel only once the setup is parked
					cancel()
				}()
			}
			start := time.Now()
			_, _, err := c.CreateChannel(ctx, []string{"a", "b", "c"}, "ex", 0)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("CreateChannel took %v", d)
			}
			close(b.gate) // the parked bind now fails
			select {
			case <-b.deletes:
			case <-time.After(5 * time.Second):
				t.Fatal("the abandoned setup never deleted its queue")
			}
			noQueueLeft(t, b)
		})
	}
}

// A cleanup that hangs never holds the setup: it returns the setup error
// within the cleanup bound, and logs the timeout.
func TestHangingCleanupIsBounded(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.deleteHang = make(chan struct{})
	t.Cleanup(func() { close(b.deleteHang) }) // lets the parked deleters end
	c, logs := cleanupClient(t, b)
	c.cleanupTimeout = 100 * time.Millisecond
	start := time.Now()
	_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	if err == nil || !strings.Contains(err.Error(), "bind") {
		t.Fatalf("err = %v, want the bind failure", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("CreateChannel took %v with a hanging cleanup", d)
	}
	logs.waitFor(t, "timed out")
}

// A cleanup that fails (the channel is closed and no fresh one opens) is
// logged and does not change the setup's error.
func TestFailedCleanupIsLoggedNotReturned(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.openFreshErr = errors.New("no channel")
	c, logs := cleanupClient(t, b)
	_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	if err == nil || !strings.Contains(err.Error(), "bind") {
		t.Fatalf("err = %v, want the bind failure", err)
	}
	logs.waitFor(t, "could not delete the queue")
}

// blockingWriter parks every write until released.
type blockingWriter struct {
	release chan struct{}
	hit     chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.hit) })
	<-w.release
	return len(p), nil
}

// A user logger that blocks on the cleanup warning does not hold the setup's
// outcome, and the warning is still logged.
func TestBlockingLoggerDoesNotHoldTheSetup(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.openFreshErr = errors.New("no channel") // the cleanup fails, so it warns
	w := &blockingWriter{release: make(chan struct{}), hit: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	c, _ := cleanupClient(t, b)
	c.logger = newJSONLogger(w)
	done := make(chan error, 1)
	go func() {
		_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("CreateChannel succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the setup was held by the logger")
	}
	select {
	case <-w.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the warning was never logged")
	}
}

// A declare that returns no error and no name fails the setup: nothing is
// bound or consumed on a nameless queue.
func TestDeclareWithoutAQueueNameFailsTheSetup(t *testing.T) {
	b := newCleanupBroker()
	b.declareEmpty = true
	c, _ := cleanupClient(t, b)
	_, ch, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	if err == nil || !strings.Contains(err.Error(), "empty queue name") {
		t.Fatalf("err = %v, want the empty queue name failure", err)
	}
	if ch != nil {
		t.Fatal("a channel was returned")
	}
	b.mu.Lock()
	binds := 0
	for _, chn := range b.channels {
		binds += chn.binds
	}
	b.mu.Unlock()
	if binds != 0 {
		t.Fatalf("binds on a nameless queue = %d", binds)
	}
}

// A setup that succeeds deletes nothing.
func TestSuccessfulSetupKeepsItsQueue(t *testing.T) {
	b := newCleanupBroker()
	c, _ := cleanupClient(t, b)
	if _, _, err := c.CreateChannel(t.Context(), []string{"a", "b"}, "ex", 0); err != nil {
		t.Fatal(err)
	}
	if got := len(b.live()); got != 1 {
		t.Fatalf("live queues = %d, want 1", got)
	}
}

// A Close that waits for a stalled broker never holds the setup's outcome:
// the failure returns while the setup channel's Close is still parked.
func TestBlockingSetupChannelCloseDoesNotHoldTheSetup(t *testing.T) {
	for name, hangDelete := range map[string]bool{"delete bounded": true, "delete answered": false} {
		t.Run(name, func(t *testing.T) {
			b := newCleanupBroker()
			b.bindFailAt = 1
			b.closeHangSetup = make(chan struct{})
			t.Cleanup(func() { close(b.closeHangSetup) })
			if hangDelete {
				b.deleteHang = make(chan struct{})
				t.Cleanup(func() { close(b.deleteHang) })
			}
			c, _ := cleanupClient(t, b)
			c.cleanupTimeout = 100 * time.Millisecond
			done := make(chan error, 1)
			go func() {
				_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "bind") {
					t.Fatalf("err = %v, want the bind failure", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the setup was held by the Close of its channel")
			}
		})
	}
}

// A slow Close of the cleanup channel does not turn a delete that worked into
// a timeout: the outcome is reported before the Close.
func TestSlowFreshChannelCloseDoesNotTurnASuccessIntoAWarning(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true // the setup channel refuses, the delete goes to a fresh one
	b.closeHangFresh = make(chan struct{})
	t.Cleanup(func() { close(b.closeHangFresh) })
	c, logs := cleanupClient(t, b)
	c.cleanupTimeout = 5 * time.Second
	start := time.Now()
	_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	if err == nil {
		t.Fatal("CreateChannel succeeded")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("CreateChannel took %v: it waited for the Close", d)
	}
	noQueueLeft(t, b)
	if got := logs.String(); got != "" {
		t.Fatalf("a successful delete logged: %s", got)
	}
}

// The delete failing on the cleanup channel is logged, leaves the setup's
// error unchanged, and the cleanup channel is closed.
func TestFailedDeleteOnTheCleanupChannelIsLoggedNotReturned(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.freshDeleteErr = errors.New("delete refused")
	c, logs := cleanupClient(t, b)
	_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	if err == nil || !strings.Contains(err.Error(), "bind") || strings.Contains(err.Error(), "delete") {
		t.Fatalf("err = %v, want the bind failure alone", err)
	}
	logs.waitFor(t, "could not delete the queue")
	waitChannelClosed(t, b, 1)
}

// waitChannelClosed waits, without sleeping, for the Close that follows the
// reported outcome of a failed setup.
func waitChannelClosed(t *testing.T, b *cleanupBroker, idx int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		closed := len(b.channels) > idx && b.channels[idx].closed
		b.mu.Unlock()
		if closed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("channel %d was never closed", idx)
		}
		runtime.Gosched()
	}
}

// A failed setup closes its own channel once the outcome is reported.
func TestFailedSetupClosesItsChannel(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	c, _ := cleanupClient(t, b)
	if _, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0); err == nil {
		t.Fatal("CreateChannel succeeded")
	}
	waitChannelClosed(t, b, 0)
}

// The warning of a failed cleanup never carries the access token, whichever
// step failed and in whichever encoding the broker echoed it.
func TestCleanupWarningNeverCarriesTheToken(t *testing.T) {
	tok := `dummy"AAAA\BBBB@secret%part+x/y`
	echo := "refused for " + strings.Join(tokenForms(tok), " | ")
	cases := map[string]func(b *cleanupBroker){
		"fresh channel does not open": func(b *cleanupBroker) { b.openFreshErr = errors.New(echo) },
		"delete on the fresh channel": func(b *cleanupBroker) { b.freshDeleteErr = errors.New(echo) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			b := newCleanupBroker()
			b.bindFailAt = 1
			b.closeOnFailure = true
			setup(b)
			c, logs := cleanupClientToken(t, b, tok)
			if _, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0); err == nil {
				t.Fatal("CreateChannel succeeded")
			}
			logs.waitFor(t, "could not delete the queue")
			out := logs.String()
			values := decodedLogValues(t, []byte(out))
			for _, form := range tokenForms(tok) {
				if strings.Contains(out, form) {
					t.Errorf("the warning carries the token form %q: %s", form, out)
				}
				for _, v := range values {
					if strings.Contains(v, form) {
						t.Errorf("a logged value carries the token form %q: %q", form, v)
					}
				}
			}
		})
	}
}

// A cleanup parked on the broker is the only one: further failed setups start
// no second cleanup goroutine or channel, and return within their bound; once
// the parked one ends, cleanups run again.
func TestRepeatedFailuresDoNotAccumulateCleanups(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.deleteHang = make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(b.deleteHang)
		}
	}
	t.Cleanup(release)
	c, logs := cleanupClient(t, b)
	c.cleanupTimeout = 100 * time.Millisecond
	fail := func() {
		t.Helper()
		b.mu.Lock()
		b.channels = nil // each setup opens a first channel again
		b.mu.Unlock()
		if _, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0); err == nil {
			t.Fatal("CreateChannel succeeded")
		}
	}
	fail()
	logs.waitFor(t, "timed out")
	for range 5 {
		fail()
	}
	logs.waitFor(t, "earlier cleanup is still waiting")
	b.mu.Lock()
	calls := b.deleteCalls
	b.mu.Unlock()
	if calls != 1 {
		t.Fatalf("QueueDelete calls = %d after 6 failures with the first parked, want 1", calls)
	}

	release()
	deadline := time.Now().Add(5 * time.Second)
	for c.cleanupBusy.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the parked cleanup never ended")
		}
		runtime.Gosched()
	}
	fail()
	select {
	case <-b.deletes:
	case <-time.After(5 * time.Second):
		t.Fatal("no cleanup ran after the parked one ended")
	}
}

func waitBusyFalse(t *testing.T, c *Client) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.cleanupBusy.Load() {
		if time.Now().After(deadline) {
			t.Fatal("cleanupBusy never released")
		}
		runtime.Gosched()
	}
}

// the first delete lands through a fresh channel and its outcome is
// delivered, but the fresh channel's Close parks. No delete is parked any
// more, yet cleanupBusy stays set, so the next failed setup's queue stays.
func TestCleanupFlagReleasedBeforeFreshChannelClose(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.closeHangFresh = make(chan struct{})
	t.Cleanup(func() { close(b.closeHangFresh) })
	c, _ := cleanupClient(t, b)
	if _, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0); err == nil {
		t.Fatal("A succeeded")
	}
	<-b.deletes // A's queue deleted via fresh channel
	b.mu.Lock()
	b.channels = nil
	b.mu.Unlock()
	if _, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0); err == nil {
		t.Fatal("B succeeded")
	}
	// B's cleanup (if any) would run on its setup channel, which is closed.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) && len(b.live()) != 0 {
		runtime.Gosched()
	}
	noQueueLeft(t, b)
}

// cleanupBusy is released when the fresh channel cannot be opened.
func TestCleanupFlagReleasedWhenFreshOpenFails(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.openFreshErr = errors.New("no channel")
	c, logs := cleanupClient(t, b)
	_, _, _ = c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	logs.waitFor(t, "could not delete")
	waitBusyFalse(t, c)
}

// released after a timeout once the parked delete ends.
func TestCleanupFlagReleasedAfterTimeout(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.deleteHang = make(chan struct{})
	c, logs := cleanupClient(t, b)
	c.cleanupTimeout = 50 * time.Millisecond
	_, _, _ = c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	logs.waitFor(t, "timed out")
	if !c.cleanupBusy.Load() {
		t.Fatal("expected busy while parked")
	}
	close(b.deleteHang)
	waitBusyFalse(t, c)
}

// ctx-cancelled setup path also releases the flag.
func TestCleanupFlagReleasedAfterCancelledSetup(t *testing.T) {
	b := newCleanupBroker()
	b.blockBindAt = 1
	b.gate = make(chan struct{})
	b.bindParked = make(chan struct{})
	c, _ := cleanupClient(t, b)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-b.bindParked; cancel() }()
	_, _, _ = c.CreateChannel(ctx, []string{"a"}, "ex", 0)
	close(b.gate)
	<-b.deletes
	waitBusyFalse(t, c)
}

// a logger that blocks on the warning must not keep the failed setup's
// channel open (its Close runs after the warning).
func TestBlockingLoggerDoesNotKeepSetupChannelOpen(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.openFreshErr = errors.New("no channel")
	w := &blockingWriter{release: make(chan struct{}), hit: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	c, _ := cleanupClient(t, b)
	c.logger = newJSONLogger(w)
	_, _, _ = c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	<-w.hit
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		cl := b.channels[0].closes > 0
		b.mu.Unlock()
		if cl {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("setup channel Close never ran while the logger was blocked")
}
