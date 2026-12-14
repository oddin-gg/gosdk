package feed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	ch := &cleanupChannel{b: b}
	b.channels = append(b.channels, ch)
	return ch, nil
}

type cleanupChannel struct {
	brokerChannel
	b      *cleanupBroker
	closed bool
	binds  int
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
	c.b.mu.Lock()
	c.closed = true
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
	logs := newLogSink()
	c := NewClient(dialTestConfig{token: "tok"}, dialTestProbe{}, newJSONLogger(logs))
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
// returns at once, and the abandoned setup still removes its queue.
func TestCancelledSetupDeletesTheDeclaredQueue(t *testing.T) {
	for name, mk := range map[string]func() (context.Context, context.CancelFunc){
		"cancel": func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		"timeout": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newCleanupBroker()
			b.blockBindAt = 2
			b.gate = make(chan struct{})
			c, _ := cleanupClient(t, b)
			ctx, cancel := mk()
			defer cancel()
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
			start := time.Now()
			_, _, err := c.CreateChannel(ctx, []string{"a", "b", "c"}, "ex", 0)
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want the ctx error", err)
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
