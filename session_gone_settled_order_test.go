package gosdk

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// A graceful drain: the loop and the consumer have exited, a message before the
// snapshot_complete is still waiting for the pump, so the settlement through the marker is
// not posted yet. The end of the session is not told until the pump has returned, and the
// settlement the pump's last delivery released reaches the recovery before it.
func TestSessionGone_SettlementOfADrainedMarkerIsToldBeforeTheSessionEnd(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	g := &sessionGone{}
	o.gone = g
	g.post = o.postGone
	g.pumpAttach() // RespCh of the pump

	req := 7
	// a replay message handed to the pump, which has not admitted it (counted, unsettled)
	o.gate.handOver()
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(req)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	g.consumerExited()
	g.loopExited()
	notesDrained(t, o) // the end, if it were told at once, has been by now: it is posted in the caller
	if n := len(l.of("gone")); n != 0 {
		t.Fatalf("the session's end was told before the pump returned")
	}
	if n := len(l.of("snapshot-settled")); n != 0 {
		t.Fatalf("settled while the message before it is unadmitted")
	}
	o.gate.settle() // the pump admits the last message
	waitFor(t, func() bool { return len(l.of("snapshot-settled")) == 1 }, "the settlement")
	if n := len(l.of("gone")); n != 0 {
		t.Fatalf("the end was told at the settlement, not after the pump")
	}
	o.pumpFinished()
	evs := l.snapshot()
	kinds := make([]string, 0, len(evs))
	for _, e := range evs {
		kinds = append(kinds, e.kind)
	}
	if len(l.of("gone")) != 1 || kinds[len(kinds)-1] != "gone" || kinds[len(kinds)-2] != "snapshot-settled" {
		t.Fatalf("facts = %v, want the settlement, then the session's end last", kinds)
	}
}

// A pump that returns with the message unadmitted (shutdown deadline): the end is told, the
// settlement never is.
func TestSessionGone_PumpThatReturnsUnsettledStillTellsTheEndWithoutASettlement(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	g := &sessionGone{}
	o.gone = g
	g.post = o.postGone
	g.pumpAttach()
	o.gate.handOver()
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(7)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	g.consumerExited()
	g.loopExited()
	o.pumpFinished()
	if len(l.of("gone")) != 1 || len(l.of("snapshot-settled")) != 0 {
		t.Fatalf("facts = %+v, want the end told and no settlement", l.snapshot())
	}
}

// A session no pump reads (a subscription never admitted) tells its end at both exits, and
// only once however often the exits are reported.
func TestSessionGone_NoPumpTellsTheEndAtTheExitsOnce(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	g := &sessionGone{}
	o.gone = g
	g.post = o.postGone
	g.consumerExited()
	g.loopExited()
	o.pumpFinished()
	g.loopExited()
	if n := len(l.of("gone")); n != 1 {
		t.Fatalf("the end was told %d times, want once", n)
	}
}

// The end is told through the session's ordered worker: a settlement the recovery has not
// taken yet (its inbox is full) is taken before the end, not after it.
func TestSessionGone_EndWaitsBehindASettlementTheRecoveryHasNotTakenYet(t *testing.T) {
	l := &factLog{}
	release := make(chan struct{})
	o := factSession(l, &stepClock{})
	o.recoveryMessageProcessor = blockingSettleProcessor{factLog: l, release: release}
	g := &sessionGone{}
	o.gone = g
	g.post = o.postGone
	g.pumpAttach()
	o.processFeedMessage(t.Context(), &types.FeedMessage{Message: snapshotCompleteMsg(7)}, types.AllMessageInterest, nil, false, nil, 0, 1)
	g.consumerExited()
	g.loopExited()
	told := make(chan struct{})
	go func() {
		o.pumpFinished()
		close(told)
	}()
	select {
	case <-told:
		t.Fatal("the end was told while the settlement was still being taken")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-told:
	case <-time.After(5 * time.Second):
		t.Fatal("the end was never told")
	}
	evs := l.snapshot()
	if n := len(evs); n < 2 || evs[n-1].kind != "gone" || evs[n-2].kind != "snapshot-settled" {
		t.Fatalf("facts = %+v, want the settlement, then the end", evs)
	}
}

// The client's pump tells its session it has returned: the session's end follows the stream's
// end, however the loop and the consumer exited before.
func TestSessionGone_ThePumpOfTheClientTellsItsSessionItHasReturned(t *testing.T) {
	l := &factLog{}
	o := factSession(l, &stepClock{})
	o.msgCh = make(chan sessionEnvelope)
	g := &sessionGone{}
	o.gone = g
	g.post = o.postGone
	c := &Client{subs: map[uuid.UUID]*Subscription{}, logger: discardLogger()}
	sub := &Subscription{
		id: uuid.New(), messages: make(chan types.SessionMessage, 4), closed: make(chan struct{}),
		underlying: &pumpFakeSession{respCh: o.msgCh, of: o}, client: c, pumpDone: make(chan struct{}),
		pumpStop: make(chan struct{}), markerWake: make(chan struct{}, 1), shutdownTimeout: time.Second,
	}
	c.wg.Add(1)
	go c.pumpSubscription(sub) // attaches itself to the session's end
	waitFor(t, func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.pump }, "the pump attached")
	g.consumerExited()
	g.loopExited()
	if n := len(l.of("gone")); n != 0 {
		t.Fatalf("the end was told (%d) while the pump still ran", n)
	}
	close(o.msgCh) // the loop's exit: the stream ends, the pump returns
	waitFor(t, func() bool { return len(l.of("gone")) == 1 }, "the end after the pump returned")
}
