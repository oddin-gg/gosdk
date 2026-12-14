package feed

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// cleanupDoneOf returns the done channel of the worker of this client only.
func cleanupDoneOf(c *Client) <-chan struct{} {
	c.cleanupMu.Lock()
	defer c.cleanupMu.Unlock()
	return c.cleanupDone
}

func workerRunning(c *Client) bool {
	done := cleanupDoneOf(c)
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// waitWorkerEnded waits, bounded, until the worker of c has ended.
func waitWorkerEnded(t *testing.T, c *Client) {
	t.Helper()
	done := cleanupDoneOf(c)
	if done == nil {
		t.Fatal("no cleanup worker was started")
	}
	recvOrFail(t, done, "the cleanup worker of this client is still running")
}

// Many first failures at once on a fresh client: one worker, no name lost.
func TestCleanupWorkerConcurrentFirstFailuresOneWorker(t *testing.T) {
	for round := 0; round < 20; round++ {
		b := newCleanupBroker()
		b.deletes = make(chan string, 64)
		b.bindFailAt = 1
		c, _ := cleanupClient(t, b)
		const n = 16
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0); err == nil {
					t.Error("succeeded")
				}
			}()
		}
		close(start)
		wg.Wait()
		seen := map[string]bool{}
		for range n {
			seen[recvOrFail(t, b.deletes, "a name was lost")] = true
		}
		if len(seen) != n {
			t.Fatalf("distinct deletes %d", len(seen))
		}
		if !workerRunning(c) {
			t.Fatal("want one running worker")
		}
		c.conn.Store(nil)
		if err := c.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		waitWorkerEnded(t, c)
	}
}

// Close races the very first hand-off: no panic, no worker left behind.
func TestCleanupWorkerCloseRacesFirstHandoff(t *testing.T) {
	for round := 0; round < 300; round++ {
		b := newCleanupBroker()
		b.deletes = make(chan string, 64)
		c, _ := cleanupClient(t, b)
		c.conn.Store(nil)
		var wg sync.WaitGroup
		wg.Add(2)
		start := make(chan struct{})
		go func() {
			defer wg.Done()
			<-start
			c.deleteAbandonedQueue(&amqp.Connection{}, b.open, "q")
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = c.Close(t.Context())
		}()
		close(start)
		wg.Wait()
		if err := c.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		c.cleanupMu.Lock()
		done := c.cleanupDone
		c.cleanupMu.Unlock()
		if done != nil {
			recvOrFail(t, done, "worker survived Close")
		}
	}
}

// A name of connection A is never deleted on a channel opened on B, and the
// channel of A is not reused for B (or reused after B).
func TestCleanupWorkerNamesStayOnTheirConnection(t *testing.T) {
	b := newCleanupBroker()
	c, _ := cleanupClient(t, b)
	connA, connB := &amqp.Connection{}, &amqp.Connection{}
	type rec struct {
		conn *amqp.Connection
		ch   *cleanupChannel
	}
	var mu sync.Mutex
	var opened []rec
	open := func(cn *amqp.Connection) (brokerChannel, error) {
		ch := &cleanupChannel{b: b, fresh: true}
		mu.Lock()
		opened = append(opened, rec{cn, ch})
		mu.Unlock()
		return ch, nil
	}
	b.mu.Lock()
	for _, n := range []string{"a1", "b1", "a2"} {
		b.queues[n] = true
	}
	b.mu.Unlock()
	c.deleteAbandonedQueue(connA, open, "a1")
	recvOrFail(t, b.deletes, "a1")
	c.deleteAbandonedQueue(connB, open, "b1")
	recvOrFail(t, b.deletes, "b1")
	c.deleteAbandonedQueue(connA, open, "a2")
	recvOrFail(t, b.deletes, "a2")
	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 3 || opened[0].conn != connA || opened[1].conn != connB || opened[2].conn != connA {
		t.Fatalf("channels opened on %d connections, mismatch", len(opened))
	}
}

// Retry on a new channel deletes only the failed job's name; a live queue of
// a successful setup stays, also when the retry path and a late answer of a
// timed-out delete are in play.
func TestCleanupWorkerSuccessfulQueueSurvivesRetryAndLateAnswer(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 2 // second setup's first bind fails
	b.failDeleteCall = 2
	b.hangDeleteCall = 3
	b.hangDeleteGate = make(chan struct{})
	gate := b.hangDeleteGate
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(gate) }) })
	c, logs := cleanupClient(t, b)
	c.cleanupTimeout = 100 * time.Millisecond
	// setup 1 succeeds
	_, _, err := c.CreateChannel(t.Context(), []string{"a"}, "ex", 0)
	if err != nil {
		t.Fatal(err)
	}
	okName := "amq.gen-1"
	// failing setups: the bind counter is per channel, so every new channel's
	// first bind is n==1; force failure through bindFailAt=1 afterwards.
	b.mu.Lock()
	b.bindFailAt = 1
	b.mu.Unlock()
	failSetup(t, c) // gen-2: delete call 1 ok
	recvOrFail(t, b.deletes, "gen-2")
	failSetup(t, c) // gen-3: delete call 2 fails on reused channel, retried (call 3 hangs -> timeout)
	logs.waitFor(t, "timed out")
	once.Do(func() { close(gate) }) // late answer
	failSetup(t, c)                 // gen-4 still deleted afterwards
	got := map[string]bool{}
	for {
		select {
		case n := <-b.deletes:
			got[n] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("gen-4 never deleted; got %v", got)
		}
		if got["amq.gen-4"] {
			break
		}
	}
	live := b.live()
	found := false
	for _, n := range live {
		if n == okName {
			found = true
		}
	}
	if !found {
		t.Fatalf("successful queue was deleted; live=%v", live)
	}
	if got[okName] {
		t.Fatal("successful queue deleted")
	}
}

// A blocked logger inside the worker: Close stays bounded.
func TestCleanupWorkerBlockedLoggerCloseBounded(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.closeOnFailure = true
	b.openFreshErr = errors.New("no channel")
	w := &blockingWriter{release: make(chan struct{}), hit: make(chan struct{})}
	c, _ := cleanupClient(t, b)
	t.Cleanup(func() { close(w.release) })
	c.logger = newJSONLogger(w)
	failSetup(t, c)
	recvOrFail(t, w.hit, "logger never hit")
	failSetup(t, c) // queued behind the blocked worker
	c.conn.Store(nil)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d > closeHandshakeBudget+2*time.Second {
		t.Fatalf("Close took %v", d)
	}
}

// Buffer full, then drained: later failures are deleted again.
func TestCleanupWorkerBufferFullThenDrained(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.hangDeleteCall = 1
	b.hangDeleteGate = make(chan struct{})
	gate := b.hangDeleteGate
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(gate) }) })
	c, logs := cleanupClient(t, b)
	c.cleanupTimeout = time.Hour
	c.cleanupBuffer = 1
	for range 4 {
		failSetup(t, c)
	}
	logs.waitFor(t, "cleanup queue is full")
	once.Do(func() { close(gate) })
	// gen-1 (held) and the one buffered are deleted; the overflow is not.
	recvOrFail(t, b.deletes, "first")
	recvOrFail(t, b.deletes, "second")
	failSetup(t, c)
	if got := recvOrFail(t, b.deletes, "later name never deleted"); got != "amq.gen-5" {
		t.Fatalf("deleted %q, want amq.gen-5", got)
	}
}

// Worker parked in a hung channel open at Close: Close bounded, worker ends
// once the open returns, and the late channel is closed.
func TestCleanupWorkerCloseWhileOpenHung(t *testing.T) {
	b := newCleanupBroker()
	b.bindFailAt = 1
	b.openHang = make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(b.openHang) }) })
	c, _ := cleanupClient(t, b)
	c.cleanupTimeout = time.Hour
	failSetup(t, c)
	// Close only once the worker is parked in the channel open.
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		parked := b.openHung
		b.mu.Unlock()
		if parked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cleanup channel open was never reached")
		}
		runtime.Gosched()
	}
	c.conn.Store(nil)
	start := time.Now()
	if err := c.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > closeHandshakeBudget+2*time.Second {
		t.Fatalf("Close took %v", d)
	}
	waitWorkerEnded(t, c)
	once.Do(func() { close(b.openHang) })
	// the late-opened cleanup channel is not leaked open: it is index 1.
	waitChannelClosed(t, b, 1)
}
