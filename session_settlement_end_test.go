package gosdk

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/recovery"
)

func pendingCount(o *oddsFeedSessionImpl) int {
	o.pending.mu.Lock()
	defer o.pending.mu.Unlock()
	return len(o.pending.ids)
}

// Recoveries that end (timed out, failed, superseded) while the pump is blocked behind a
// message do not leave their settlements in the gate: the gate and the pending map stay
// empty, with the markers off as well as on.
func TestSettlementEnd_EndedRecoveriesLeaveNothingBehindABlockedPump(t *testing.T) {
	for _, markers := range []bool{false, true} {
		l := &factLog{}
		o := factSession(l, &stepClock{})
		c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger(), cfg: Config{recoveryMarkers: markers}}
		sub := &Subscription{id: uuid.New(), underlying: o, client: c}
		c.subs[sub.id] = sub
		o.gate.handOver() // a delivery the slow subscriber has not taken
		for id := 1; id <= 400; id++ {
			takeSnapshotComplete(t, o, id)
			c.onRequestEnd(recovery.RequestEnd{ProducerID: 3, RequestID: id})
			if n := waitingInGate(o); n > 1 {
				t.Fatalf("markers=%v: %d settlements in the gate after %d recoveries ended", markers, n, id)
			}
		}
		if n, p := waitingInGate(o), pendingCount(o); n != 0 || p != 0 {
			t.Fatalf("markers=%v: %d waiters and %d pending after every recovery ended, want 0", markers, n, p)
		}
		o.gate.settle()
		o.notes.post(func() {})
		if got := l.of("snapshot-settled"); len(got) != 0 {
			t.Fatalf("markers=%v: settlements told for recoveries that were over: %d", markers, len(got))
		}
	}
}

// The end of a recovery can come the moment its receipt was handled, before the session has
// registered the waiter: the waiter is then never registered.
func TestSettlementEnd_AnEndBeforeTheWaiterIsRegisteredLeavesNothing(t *testing.T) {
	var p pendingSettlements
	k := settlementKey{3, 7}
	if !p.reserve(k) {
		t.Fatal("not reserved")
	}
	if w := p.end(k); w != 0 {
		t.Fatalf("end returned waiter %d for a reservation without one", w)
	}
	if p.begin(k) {
		t.Fatal("a waiter may be registered for a request whose recovery ended")
	}
	if len(p.ids) != 0 {
		t.Fatalf("%d entries left", len(p.ids))
	}
	// and an end between begin and attach
	p.reserve(k)
	if !p.begin(k) {
		t.Fatal("begin refused a live request")
	}
	p.end(k)
	if p.attach(k, 5) {
		t.Fatal("a waiter was attached to a request whose recovery ended")
	}
	if len(p.ids) != 0 {
		t.Fatalf("%d entries left", len(p.ids))
	}
	// an end for a request nothing reserved is ignored: it creates nothing
	p.end(settlementKey{3, 99})
	if len(p.ids) != 0 {
		t.Fatalf("an end for an unknown request created an entry")
	}
}

// When the session stops, the waiters still in the gate are released, and nothing is
// registered afterwards.
func TestSettlementEnd_TheStopReleasesTheWaiters(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.gate.handOver()
	for id := 1; id <= 50; id++ {
		takeSnapshotComplete(t, o, id)
	}
	if n := waitingInGate(o); n != 50 {
		t.Fatalf("%d waiters, want 50", n)
	}
	o.releaseSettlements()
	if n, p := waitingInGate(o), pendingCount(o); n != 0 || p != 0 {
		t.Fatalf("%d waiters and %d pending after the stop, want 0", n, p)
	}
	takeSnapshotComplete(t, o, 99)
	if n := waitingInGate(o); n != 0 {
		t.Fatalf("a settlement was registered after the stop: %d", n)
	}
}

// The gate's cancel removes a waiter that has not become ready, releases what it held, and
// is a no-op for one that ran or for id 0.
func TestSettlementEnd_GateCancel(t *testing.T) {
	var g completionGate
	g.handOver()
	ran, released := false, false
	id := g.after(func() { ran = true }, func() {}, func() { released = true })
	if id == 0 {
		t.Fatal("a waiter that waits has no id")
	}
	if !g.cancel(id) || !released {
		t.Fatal("cancel did not remove the waiter and release it")
	}
	if g.cancel(id) || g.cancel(0) {
		t.Fatal("cancel of a gone waiter or id 0 reported success")
	}
	g.settle()
	if ran {
		t.Fatal("a cancelled waiter ran")
	}
}

// A pump that returns settles nothing more: its session releases the waiters.
func TestSettlementEnd_ThePumpReturningReleasesTheWaiters(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.gate.handOver()
	for id := 1; id <= 5; id++ {
		takeSnapshotComplete(t, o, id)
	}
	o.pumpFinished()
	if n, p := waitingInGate(o), pendingCount(o); n != 0 || p != 0 {
		t.Fatalf("%d waiters and %d pending after the pump returned, want 0", n, p)
	}
}

// endingProcessor tells the end of the recovery from inside the receipt: the end comes
// before the session has registered its waiter.
type endingProcessor struct {
	*factLog
	o *oddsFeedSessionImpl
}

func (p endingProcessor) OnSnapshotCompleteReceived(ctx context.Context, s uuid.UUID, prod, req int, taken recovery.Stamp) (bool, error) {
	awaits, err := p.factLog.OnSnapshotCompleteReceived(ctx, s, prod, req, taken)
	p.o.requestEnded(prod, req)
	return awaits, err
}

func TestSettlementEnd_AnEndDuringTheReceiptRegistersNoWaiter(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.recoveryMessageProcessor = endingProcessor{factLog: l, o: o}
	o.gate.handOver()
	for id := 1; id <= 20; id++ {
		takeSnapshotComplete(t, o, id)
	}
	if n, p := waitingInGate(o), pendingCount(o); n != 0 || p != 0 {
		t.Fatalf("%d waiters and %d pending for recoveries that ended before their waiters were registered", n, p)
	}
}
