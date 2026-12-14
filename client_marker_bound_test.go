package gosdk

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

func refusedEventRecovery(req int) recovery.RequestEnd {
	return recovery.RequestEnd{ProducerID: 3, RequestID: req, Event: true, Sessions: []uuid.UUID{harnessSession}}
}

// A consumer that does not read Messages() while event recoveries keep being refused: the
// markers owed stop at the bound, the subscription ends with ErrRecoveryMarkersOverflow, what
// waited is released, and the recovery's own goroutine, which tells the ends, is never blocked.
func TestMarkerBound_AStalledConsumerEndsTheSubscriptionAndReleasesItsMarkers(t *testing.T) {
	_, _, c, sub := finalMarkerHarness(t, 1, 300*time.Millisecond)
	sub.messages <- types.SessionMessage{} // full, and nobody reads
	told := make(chan struct{})
	go func() {
		defer close(told)
		for i := range maxPendingMarkers * 3 {
			c.onRequestEnd(refusedEventRecovery(i)) // the actor's goroutine: it must not block
		}
	}()
	select {
	case <-told:
	case <-time.After(10 * time.Second):
		t.Fatal("the ends of the recoveries were not all told: the actor was blocked")
	}
	select {
	case <-sub.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the subscription did not end although it was owed more markers than the bound")
	}
	if !errors.Is(sub.Err(), ErrRecoveryMarkersOverflow) {
		t.Fatalf("Err() = %v, want ErrRecoveryMarkersOverflow", sub.Err())
	}
	if sub.markersQueued() {
		t.Fatal("markers still wait for a subscription that ended")
	}
}

// The bound is on the markers owed, wherever they wait: with the pump stuck, the queue behind it
// never holds more than the bound.
func TestMarkerBound_TheQueueNeverHoldsMoreThanTheBound(t *testing.T) {
	_, _, c, sub := finalMarkerHarness(t, 1, 5*time.Second)
	sub.messages <- types.SessionMessage{}
	for i := range maxPendingMarkers + 50 {
		c.onRequestEnd(refusedEventRecovery(i))
		sub.markerMu.Lock()
		n := len(sub.markers)
		sub.markerMu.Unlock()
		if n > maxPendingMarkers {
			t.Fatalf("%d markers queued after %d ends, over the bound %d", n, i+1, maxPendingMarkers)
		}
	}
	if !sub.markersOverflow.Load() {
		t.Fatal("the subscription is not marked as over its bound")
	}
}

// A consumer that reads, however many recoveries end, never reaches the bound. The bound is
// held by construction, not by the scheduler: the producer of the ends never runs more than
// half the bound ahead of what the consumer has read, so the markers owed stay far below it
// whatever the consumer's speed.
func TestMarkerBound_AReadingConsumerNeverOverflows(t *testing.T) {
	_, _, c, sub := finalMarkerHarness(t, 4, 5*time.Second)
	const total = maxPendingMarkers * 3
	const window = maxPendingMarkers / 2
	var read atomic.Int64
	progress := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for read.Load() < total {
			select {
			case <-sub.Messages():
				read.Add(1)
				select {
				case progress <- struct{}{}:
				default:
				}
			case <-time.After(10 * time.Second):
				return
			}
		}
	}()
	for i := range total {
		for int64(i)-read.Load() >= window { // wait for the consumer: the handshake
			select {
			case <-progress:
			case <-time.After(10 * time.Second):
				t.Fatalf("the consumer stopped reading at %d of %d", read.Load(), total)
			}
		}
		c.onRequestEnd(refusedEventRecovery(i))
	}
	<-done
	if got := read.Load(); got != total {
		t.Fatalf("read %d markers, want %d", got, total)
	}
	if sub.markersOverflow.Load() || sub.Err() != nil {
		t.Fatalf("a reading consumer overflowed: %v", sub.Err())
	}
}

// A graceful close that won the race against the abort does not hide the overflow.
func TestMarkerBound_ACloseThatWonTheRaceStillReportsTheOverflow(t *testing.T) {
	o, _, _, sub := finalMarkerHarness(t, 8, 5*time.Second)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	for range maxPendingMarkers + 1 { // abortWithErr finds the shutdown already running: no-op
		sub.reserveMarker()
	}
	// let the stream end so that the close completes
	close(o.msgCh)
	select {
	case err := <-closeErr:
		if !errors.Is(err, ErrRecoveryMarkersOverflow) {
			t.Fatalf("Close = %v, want ErrRecoveryMarkersOverflow", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
}

// A marker that was queued behind the gate before the subscription went over its bound, and
// reaches the subscription after it, is dropped: nothing is queued for an ended subscription.
func TestMarkerBound_ALateMarkerOfAnOverflowedSubscriptionIsDropped(t *testing.T) {
	_, _, _, sub := finalMarkerHarness(t, 1, 300*time.Millisecond)
	sub.markersOverflow.Store(true)
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 1})
	if sub.markersQueued() {
		t.Fatal("a marker was queued for a subscription over its bound")
	}
}

// A pump that is stopped while idle with markers queued records them as lost.
func TestFinalMarker_AnIdlePumpStoppedWithMarkersQueuedRecordsThemLost(t *testing.T) {
	respCh := make(chan sessionEnvelope)
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: true}}
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: respCh}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
	}
	c.subs[sub.id] = sub
	sub.enqueueMarker(types.RecoveryMarker{RequestID: 5})
	<-sub.markerWake // only the stop is left for the pump to see
	close(sub.pumpStop)
	c.wg.Add(1)
	go c.pumpSubscription(sub)
	select {
	case <-sub.pumpDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump did not stop")
	}
	if !sub.markersLost.Load() {
		t.Fatal("a marker queued when the pump stopped was not recorded as lost")
	}
}

// A graceful Close has started and waits for a consumer that does not read; the markers go
// over their bound during the drain (the abort cannot start another shutdown) and the drain
// deadline then expires: Close reports both causes, so the discarded markers are not hidden
// behind the deadline.
func TestMarkerBound_AnOverflowDuringAGracefulDrainIsReportedWithTheDeadline(t *testing.T) {
	_, _, c, sub := finalMarkerHarness(t, 1, 300*time.Millisecond)
	sub.messages <- types.SessionMessage{} // full, and nobody reads
	closed := make(chan error, 1)
	go func() { closed <- sub.Close(t.Context()) }()
	waitFor(t, func() bool { return sub.graceful.Load() }, "the graceful drain started")
	for i := range maxPendingMarkers + 5 {
		c.onRequestEnd(refusedEventRecovery(i))
	}
	if !sub.markersOverflow.Load() {
		t.Fatal("the subscription did not go over its bound")
	}
	err := <-closed
	if !errors.Is(err, ErrRecoveryMarkersOverflow) {
		t.Fatalf("Close = %v, want ErrRecoveryMarkersOverflow among its causes", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want the drain deadline among its causes", err)
	}
}

// The bound sits before every queue a marker waits in, not only the subscription's own: with a
// delivery held unsettled the markers wait in the session's completion gate, and with the loop
// busy building a message they wait in its notices. Either way no more than the bound is ever
// accepted, the end after it ends the subscription, and the ends after that grow nothing.
func TestMarkerBound_TheQueuesBehindTheSubscriptionNeverHoldMoreThanTheBound(t *testing.T) {
	holders := map[string]struct {
		hold  func(o *oddsFeedSessionImpl)
		count func(o *oddsFeedSessionImpl) int
	}{
		"gate busy with an unsettled delivery": {
			hold: func(o *oddsFeedSessionImpl) { o.gate.handOver() },
			count: func(o *oddsFeedSessionImpl) int {
				o.gate.mu.Lock()
				defer o.gate.mu.Unlock()
				return len(o.gate.waiting)
			},
		},
		"loop busy inside the construction of a message": {
			hold: func(o *oddsFeedSessionImpl) { o.notices.begin() }, // running, and it handles nothing
			count: func(o *oddsFeedSessionImpl) int {
				o.notices.mu.Lock()
				defer o.notices.mu.Unlock()
				return len(o.notices.pending)
			},
		},
	}
	for name, h := range holders {
		t.Run(name, func(t *testing.T) {
			o, _, c, sub := finalMarkerHarness(t, 1, 5*time.Second)
			h.hold(o)
			for i := range maxPendingMarkers {
				c.onRequestEnd(refusedEventRecovery(i))
			}
			if sub.markersOverflow.Load() {
				t.Fatalf("over the bound after exactly %d ends", maxPendingMarkers)
			}
			if got := h.count(o); got != maxPendingMarkers {
				t.Fatalf("%d markers wait behind the session, want exactly %d", got, maxPendingMarkers)
			}
			c.onRequestEnd(refusedEventRecovery(maxPendingMarkers))
			if !sub.markersOverflow.Load() {
				t.Fatal("the end after the bound did not overflow the subscription")
			}
			select {
			case <-sub.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the subscription did not end")
			}
			if !errors.Is(sub.Err(), ErrRecoveryMarkersOverflow) {
				t.Fatalf("Err() = %v, want ErrRecoveryMarkersOverflow", sub.Err())
			}
			for i := range 100 {
				c.onRequestEnd(refusedEventRecovery(maxPendingMarkers + 1 + i))
			}
			// the subscription is gone and its pump with it: nothing settles what waits in the
			// gate, so it is released, and the ends after the overflow grow nothing
			want := maxPendingMarkers
			if name == "gate busy with an unsettled delivery" {
				want = 0
			}
			waitFor(t, func() bool { return h.count(o) == want }, "the markers behind the ended subscription to be released")
			if got := h.count(o); got != want {
				t.Fatalf("%d markers wait behind the session after the overflow, want %d", got, want)
			}
		})
	}
}
