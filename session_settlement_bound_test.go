package gosdk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// notesDrained returns once the session's ordered worker has run everything posted to it
// before the call: a negative assertion made after it cannot pass only because the worker
// had not been scheduled yet. (noteQueue.post returns before the callback runs.)
func notesDrained(t *testing.T, o *oddsFeedSessionImpl) {
	t.Helper()
	ran := make(chan struct{})
	o.notes.post(func() { close(ran) })
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the session's worker never ran")
	}
}

func waitingInGate(o *oddsFeedSessionImpl) int {
	o.gate.mu.Lock()
	defer o.gate.mu.Unlock()
	return len(o.gate.waiting)
}

// While one delivery is not settled, a flood of snapshot_completes of requests the recovery
// does not await (another client's, unknown) is acked and registers no settlement: the gate
// stays empty, whatever the number.
func TestSettlementBound_ForeignMarkersRegisterNothingBehindABlockedDelivery(t *testing.T) {
	l := &factLog{unawaited: map[int]bool{}}
	o := factSession(l, &stepClock{})
	o.gate.handOver() // a delivery on its way to a slow subscriber
	for id := 1000; id < 1500; id++ {
		l.unawaited[id] = true
		takeSnapshotComplete(t, o, id)
	}
	if n := waitingInGate(o); n != 0 {
		t.Fatalf("%d settlements waiting in the gate for markers nothing awaits, want 0", n)
	}
	// the reservation made before the receipt is released too, while the delivery is blocked
	if n := pendingCount(o); n != 0 {
		t.Fatalf("%d reservations kept for markers nothing awaits, want 0", n)
	}
	o.gate.settle()
	notesDrained(t, o)
	if got := l.of("snapshot-settled"); len(got) != 0 {
		t.Fatalf("settlements told for foreign markers: %+v", got)
	}
}

// refusingReceipt is a recovery that does not take a snapshot_complete in.
type refusingReceipt struct{ *factLog }

func (refusingReceipt) OnSnapshotCompleteReceived(context.Context, uuid.UUID, int, int, recovery.Stamp) (bool, error) {
	return false, errors.New("closed")
}

// A snapshot_complete the recovery refuses (the delivery stays unacked) leaves no reservation.
func TestSettlementBound_ARefusedReceiptLeavesNoReservation(t *testing.T) {
	o := factSession(&factLog{}, &stepClock{})
	o.recoveryMessageProcessor = refusingReceipt{&factLog{}}
	for id := 1; id <= 50; id++ {
		takeSnapshotComplete(t, o, id)
	}
	if n := pendingCount(o); n != 0 {
		t.Fatalf("%d reservations kept for refused receipts, want 0", n)
	}
}

// The raw envelope of an awaited snapshot_complete cannot be handed over (the session is
// going): the reservation made for it is released, and nothing waits in the gate.
func TestSettlementBound_ACancelledRawHandoverLeavesNoReservation(t *testing.T) {
	o := factSession(&factLog{}, &stepClock{})
	o.msgCh = make(chan sessionEnvelope) // nobody reads: only the cancelled context ends the send
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for id := 1; id <= 50; id++ {
		o.processFeedMessage(ctx, &types.FeedMessage{
			Message: &feedXML.SnapshotComplete{ProductID: 3, RequestID: id},
		}, types.AllMessageInterest, func() {}, true, &types.RawFeedMessage{}, 0, 1)
	}
	if n := pendingCount(o); n != 0 {
		t.Fatalf("%d reservations kept for handovers that never happened, want 0", n)
	}
	if n := waitingInGate(o); n != 0 {
		t.Fatalf("%d waiters in the gate, want 0", n)
	}
}

// A request awaited keeps one settlement however often its marker repeats while it is
// pending; it is registered again once the pending one has been posted.
func TestSettlementBound_ARepeatedMarkerOfAnAwaitedRequestKeepsOneSettlement(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.gate.handOver()
	for range 200 {
		takeSnapshotComplete(t, o, 7)
	}
	if n := waitingInGate(o); n != 1 {
		t.Fatalf("%d settlements waiting for one request, want 1", n)
	}
	takeSnapshotComplete(t, o, 8)
	if n := waitingInGate(o); n != 2 {
		t.Fatalf("%d settlements waiting for two requests, want 2", n)
	}
	o.gate.settle()
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 2 }, "one settlement per request")
	// pending cleared once posted: a later marker of the same request registers again
	waitFor(t, func() bool { o.pending.mu.Lock(); defer o.pending.mu.Unlock(); return len(o.pending.ids) == 0 }, "pending cleared")
	takeSnapshotComplete(t, o, 7)
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 3 }, "a settlement after the first was posted")
}

// The pump is gone, so nothing settles any more: the waiters of the gate are released
// (release runs, fn never does), and one that would have to wait is not kept.
func TestCompletionGate_StopReleasesTheWaitersAndKeepsNoMore(t *testing.T) {
	var g completionGate
	g.handOver()
	ran, released := 0, 0
	g.after(func() { ran++ }, func() {}, func() { released++ })
	g.after(func() { ran++ }, func() {}, func() { released++ })
	g.stop()
	if released != 2 || ran != 0 || len(g.waiting) != 0 {
		t.Fatalf("after stop: released %d, ran %d, waiting %d; want 2, 0, 0", released, ran, len(g.waiting))
	}
	g.after(func() { ran++ }, func() {}, func() { released++ })
	if len(g.waiting) != 0 || ran != 0 {
		t.Fatalf("a waiter asked for after stop is kept (%d) or ran (%d)", len(g.waiting), ran)
	}
	g.settle() // a late settlement runs nothing
	if ran != 0 {
		t.Fatal("a released waiter ran")
	}
}
