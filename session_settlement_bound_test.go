package gosdk

import (
	"testing"
)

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
	o.gate.settle()
	o.notes.post(func() {})
	if got := l.of("snapshot-settled"); len(got) != 0 {
		t.Fatalf("settlements told for foreign markers: %+v", got)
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
