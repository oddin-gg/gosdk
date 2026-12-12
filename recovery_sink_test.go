package gosdk

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// The path from the recovery to RecoveryEvents() has no drop-oldest hop: a burst of
// more than the old 1,024-entry channel holds, published through the sink the recovery
// manager is given, with nothing reading RecoveryEvents(), loses no completion, and the
// last status of every producer is the last one published.
func TestRecoverySink_BurstBeyondTheOldChannelKeepsEveryCompletionAndTheLastStatus(t *testing.T) {
	c, _, _ := newFixtureCountingCatalogClient(t)
	const burst = 3 * 1024
	for i := range burst {
		c.onRecoveryMessage(types.RecoveryMessage{ProducerStatus: fakeStatus{prod: i % 2, down: i%2 == 0 && i < burst-2}})
		c.onRecoveryMessage(types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: i + 1}})
	}
	// the consumer starts reading only now
	seen := make(map[int]bool)
	last := map[int]types.ProducerStatus{}
	var prev uint64
	for completions := 0; completions < burst; {
		ev := waitEvent(t, c)
		if ev.Seq <= prev {
			t.Fatalf("Seq %d after %d", ev.Seq, prev)
		}
		prev = ev.Seq
		switch ev.Kind {
		case RecoveryEventKindEventRecovery:
			seen[ev.EventRecovery.RequestID()] = true
			completions++
		case RecoveryEventKindProducerStatus:
			last[ev.ProducerStatus.Producer().ID()] = ev.ProducerStatus
		case RecoveryEventKindUnknown:
			t.Fatalf("unknown kind %+v", ev)
		}
	}
	for i := 1; i <= burst; i++ {
		if !seen[i] {
			t.Fatalf("completion of request %d lost", i)
		}
	}
	// the statuses were coalesced: read what is left of them
	for len(last) < 2 {
		ev := waitEvent(t, c)
		last[ev.ProducerStatus.Producer().ID()] = ev.ProducerStatus
	}
	if last[0].IsDown() || last[1].IsDown() {
		t.Fatalf("the last status of a producer is not the last published: %v %v", last[0].IsDown(), last[1].IsDown())
	}
}

// A consumer that never reads cannot make the queue grow without bound: past
// maxPendingCompletions the oldest waiting completion goes, a throttled WARN says so, and Seq
// skips the dropped numbers.
func TestRecoverySink_UnreadCompletionsAreBoundedAndTheDropShowsInSeqAndTheLog(t *testing.T) {
	c, _, rec := newFixtureCountingCatalogClient(t)
	// the public buffer fills first, then the queue holds up to the cap (the event the
	// goroutine holds blocked on the send included); 50 more drop the 50 oldest of those
	const drops = 50
	total := recoveryEventBuffer + maxPendingCompletions + drops
	// first the buffer is full: the queue goroutine moves events concurrently, so the rest
	// is pushed only once it has handed all of them over
	for i := 1; i <= recoveryEventBuffer; i++ {
		c.onRecoveryMessage(types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: i}})
	}
	waitFor(t, func() bool {
		c.recvQueue.mu.Lock()
		defer c.recvQueue.mu.Unlock()
		return c.recvQueue.seq == uint64(recoveryEventBuffer) && len(c.recvQueue.items) == 0
	}, "the queue goroutine to have filled the buffer")
	// the first one past the buffer goes alone, and the burst follows only once the goroutine
	// holds it for the blocked send: until then it is not committed and the burst could evict it
	c.onRecoveryMessage(types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: recoveryEventBuffer + 1}})
	waitFor(t, func() bool {
		c.recvQueue.mu.Lock()
		defer c.recvQueue.mu.Unlock()
		return c.recvQueue.pinned && len(c.recvQueue.items) > 0 && c.recvQueue.items[0].ev.EventRecovery.RequestID() == recoveryEventBuffer+1
	}, "the goroutine to hold the first completion past the buffer")
	for i := recoveryEventBuffer + 2; i <= total; i++ {
		c.onRecoveryMessage(types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: i}})
	}
	c.recvQueue.mu.Lock()
	waiting := c.recvQueue.completions
	c.recvQueue.mu.Unlock()
	if waiting > maxPendingCompletions {
		t.Fatalf("%d completions wait, over the cap %d", waiting, maxPendingCompletions)
	}
	// the warning is told from its own goroutine (see warnAsync): it is waited for, and the
	// count is taken once the whole test has run, so that a second one, late, is seen too
	countWarns := func() int {
		n := 0
		for _, m := range rec.messages() {
			if strings.Contains(m, "RecoveryEvents() is not being read") {
				n++
			}
		}
		return n
	}
	waitFor(t, func() bool { return countWarns() > 0 }, "the drop warning")
	delivered, lastSeq := 0, uint64(0)
	firstGapAfter := 0
	for delivered < total-drops {
		ev := waitEvent(t, c)
		if delivered > 0 && ev.Seq != lastSeq+1 && firstGapAfter == 0 {
			firstGapAfter = ev.EventRecovery.RequestID()
			if ev.Seq != lastSeq+1+drops {
				t.Fatalf("gap of %d numbers, want %d", ev.Seq-lastSeq-1, drops)
			}
		}
		lastSeq = ev.Seq
		delivered++
	}
	// the completion the goroutine holds for the send (first after the buffer) is committed: the
	// oldest waiting ones behind it are the ones dropped
	if want := recoveryEventBuffer + drops + 2; firstGapAfter != want {
		t.Fatalf("the gap is before request %d, want the oldest waiting ones dropped: before %d", firstGapAfter, want)
	}
	if lastSeq != uint64(total) {
		t.Fatalf("last Seq %d, want %d", lastSeq, total)
	}
	if warns := countWarns(); warns != 1 {
		t.Fatalf("%d warnings for %d drops, want 1 (throttled)", warns, drops)
	}
}

// The recovery manager the client builds, at construction and again after a reset of the
// connection layer, has the client's sink and request-end handler: what it publishes reaches
// RecoveryEvents(), and the end of a recovery the subscription's session awaited reaches the
// subscription as a marker.
func TestRecoveryWiring_ManagerOfTheClientHasTheSinkAndTheEndHandlerAcrossAReset(t *testing.T) {
	c, _, _ := newFixtureCountingCatalogClient(t, WithRecoveryMarkers(true))
	_, _, _, sub := wiringSubscription(t, c)
	check := func(stage string) { checkRecoveryWiring(t, c, sub, stage) }
	check("at construction")
	c.resetConnectionLayer()
	check("after resetConnectionLayer")
}

// checkRecoveryWiring exercises both callbacks of the client's current recovery manager: what
// the sink is given reaches RecoveryEvents(), and the end of a recovery the subscription's
// session awaited reaches the subscription as a marker.
func checkRecoveryWiring(t *testing.T, c *Client, sub *Subscription, stage string) {
	t.Helper()
	m := c.recoveryManager.Load()
	sink, end := m.RecoverySink(), m.RequestEndHandler()
	if sink == nil || end == nil {
		t.Fatalf("%s: sink set = %v, end handler set = %v", stage, sink != nil, end != nil)
	}
	sink(types.RecoveryMessage{EventRecoveryMessage: fakeEventRecovery{requestID: 41}})
	if ev := waitEvent(t, c); ev.EventRecovery == nil || ev.EventRecovery.RequestID() != 41 {
		t.Fatalf("%s: event %+v, want the completion the sink was given", stage, ev)
	}
	end(recovery.RequestEnd{ProducerID: 3, RequestID: 41, Event: true, Completed: true, Sessions: []uuid.UUID{sub.underlying.ID()}})
	mk := sub.takeMarkers()
	if len(mk) != 1 || mk[0].RecoveryMarker == nil || mk[0].RecoveryMarker.RequestID != 41 {
		t.Fatalf("%s: markers %+v, want the one of request 41", stage, mk)
	}
}

// The broker-only branch of rollbackPartialNormal replaces the recovery manager directly:
// the replacement has the sink and the end handler too, so a retry after the rollback
// publishes to RecoveryEvents() and queues markers.
func TestRecoveryWiring_BrokerOnlyRollbackReplacementManagerHasTheSinkAndTheEndHandler(t *testing.T) {
	c, _, _ := newFixtureCountingCatalogClient(t, WithRecoveryMarkers(true))
	_, _, _, sub := wiringSubscription(t, c)
	before := c.recoveryManager.Load()
	c.rollbackPartialNormal(t.Context(), nil, before, c.rabbitMQClient.Load(), modeBrokerOnly)
	if c.recoveryManager.Load() == before {
		t.Fatal("the manager was not replaced")
	}
	checkRecoveryWiring(t, c, sub, "after the broker-only rollback")
}

// wiringSubscription registers a subscription of the harness kind on the client.
func wiringSubscription(t *testing.T, c *Client) (*oddsFeedSessionImpl, *factLog, *Client, *Subscription) {
	t.Helper()
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope)
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
	}
	c.subsMu.Lock()
	if c.subs == nil {
		c.subs = map[uuid.UUID]*Subscription{}
	}
	c.subs[sub.id] = sub
	c.subsMu.Unlock()
	return o, l, c, sub
}
