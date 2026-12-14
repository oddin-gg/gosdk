package recovery

import (
	"errors"
	"testing"
	"time"
)

// A snapshot_complete has two facts per session: its receipt, which is what the acceptance
// and the deadline go by, and the settlement, that the session has admitted every message it
// handed before it. The recovery completes, and the producer comes up, only when every
// awaited session has both.

// The receipt alone completes nothing: the producer stays down until the session settled.
func TestSettled_ReceiptAloneDoesNotCompleteAndTheSettlementDoes(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotCompleteReceived(1, pre, r.requestID)
	if !f.isDown(pre) || len(finishesOf(f, r.requestID)) != 0 {
		t.Fatalf("completed on the receipt alone: down=%v ends=%+v", f.isDown(pre), finishesOf(f, r.requestID))
	}
	f.markerSettled(1, pre, r.requestID)
	if f.isDown(pre) {
		t.Fatal("producer still down after the session settled")
	}
	if es := finishesOf(f, r.requestID); len(es) != 1 || !es[0].Completed {
		t.Fatalf("ends = %+v, want one completed", es)
	}
}

// With two sessions the recovery waits for the one that has not settled, whichever order
// the facts come in.
func TestSettled_WaitsForEveryAwaitedSessionToHaveBoth(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.snapshotCompleteReceived(2, pre, r.requestID)
	if !f.isDown(pre) {
		t.Fatal("up while session 2 had not settled")
	}
	f.markerSettled(1, pre, r.requestID) // a repeat changes nothing
	if !f.isDown(pre) {
		t.Fatal("up on a repeated settlement of session 1")
	}
	f.markerSettled(2, pre, r.requestID)
	if f.isDown(pre) {
		t.Fatal("down although both sessions have the marker and settled")
	}
}

// A settlement of a session that has not received the marker (a reset's replaced queue)
// completes nothing.
func TestSettled_WithoutAReceiptCompletesNothing(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.markerSettled(1, pre, r.requestID)
	if !f.isDown(pre) || len(finishesOf(f, r.requestID)) != 0 {
		t.Fatal("completed on a settlement with no receipt")
	}
	// the stale settlement is not kept: an accepted receipt that comes later needs a
	// settlement of its own
	f.snapshotCompleteReceived(1, pre, r.requestID)
	if !f.isDown(pre) || len(finishesOf(f, r.requestID)) != 0 {
		t.Fatal("completed on the receipt, with only the settlement that came before it")
	}
	f.markerSettled(1, pre, r.requestID)
	if f.isDown(pre) {
		t.Fatal("not completed once the receipt was settled")
	}
}

// A consumer that is slow to settle must not make the snapshot-complete deadline expire:
// the deadline goes by the receipt. No second request, no failure; the producer comes up
// when the session settles, however long after.
func TestSettled_SlowSettlementIsNoDeadlineAndAsksForNothingAgain(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	asked := len(f.snapshots(pre))
	f.snapshotCompleteReceived(1, pre, r.requestID)
	f.runWithAlives(3 * f.m.settings.snapshotCompleteTimeout)
	if got := len(f.snapshots(pre)); got != asked {
		t.Fatalf("%d requests after a slow settlement, want the %d asked", got, asked)
	}
	if es := finishesOf(f, r.requestID); len(es) != 0 {
		t.Fatalf("the recovery ended while the session was only slow to settle: %+v", es)
	}
	f.markerSettled(1, pre, r.requestID)
	if f.isDown(pre) {
		t.Fatal("producer down after the slow session settled")
	}
	if es := finishesOf(f, r.requestID); len(es) != 1 || !es[0].Completed {
		t.Fatalf("ends = %+v, want one completed", es)
	}
}

// A session that closes while the others have settled lets the recovery complete, as it did
// when only the receipt counted.
func TestSettled_ClosingTheLastUnsettledSessionCompletes(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.snapshotCompleteReceived(2, pre, r.requestID)
	f.close(2)
	if f.isDown(pre) {
		t.Fatal("producer down although the only session that had not settled closed")
	}
}

// For an event recovery: the receipt alone leaves it in flight, the settlement ends it as
// completed; and a slow settlement is no deadline.
func TestSettled_EventRecoveryWaitsForTheSettlement(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.snapshotCompleteReceived(1, pre, id)
	f.runWithAlives(3 * f.m.settings.snapshotCompleteTimeout)
	if es := finishesOf(f, id); len(es) != 0 {
		t.Fatalf("the event recovery ended before the session settled: %+v", es)
	}
	f.markerSettled(1, pre, id)
	if es := finishesOf(f, id); len(es) != 1 || !es[0].Completed || !es[0].Event {
		t.Fatalf("ends = %+v, want one completed event recovery", es)
	}
}

// A session that closes, or is taken out of the recovery, while another has taken the marker
// and not settled, does not complete the recovery: the unsettled session still holds it.
func TestSettled_ACloseOrADropOfAnotherSessionLeavesTheUnsettledOneHoldingIt(t *testing.T) {
	for _, how := range []string{"close", "drop"} {
		f := newFeed(t)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.alive(pre)
		r := f.lastSnapshot(pre)
		f.accept(r)
		f.snapshotCompleteReceived(1, pre, r.requestID) // received, not settled
		if how == "close" {
			f.snapshotComplete(2, pre, r.requestID)
		}
		switch how {
		case "close":
			f.close(2)
		case "drop":
			f.cat.disabled[pre] = true
			f.m.recoveryDiscarded(sid(2), pre, r.requestID)
		}
		if how == "close" && !f.isDown(pre) || how == "drop" && len(finishesOf(f, r.requestID)) != 0 {
			t.Fatalf("%s: the recovery ended while session 1 had not settled: down=%v ends=%+v", how, f.isDown(pre), finishesOf(f, r.requestID))
		}
		f.markerSettled(1, pre, r.requestID)
		if len(finishesOf(f, r.requestID)) != 1 {
			t.Fatalf("%s: ends = %+v after session 1 settled, want one", how, finishesOf(f, r.requestID))
		}
	}
}

// The same for an event recovery.
func TestSettled_ACloseOrADropOfAnotherSessionLeavesTheUnsettledOneHoldingAnEventRecovery(t *testing.T) {
	for _, how := range []string{"close", "drop"} {
		f := newFeed(t)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.alive(pre)
		first := f.lastSnapshot(pre)
		f.accept(first)
		f.snapshotComplete(1, pre, first.requestID)
		f.snapshotComplete(2, pre, first.requestID)
		id := f.recoverEvent(pre)
		f.acceptEvent(id)
		f.snapshotCompleteReceived(1, pre, id)
		if how == "close" {
			f.snapshotComplete(2, pre, id)
		}
		switch how {
		case "close":
			f.close(2)
		case "drop":
			f.cat.disabled[pre] = true
			f.m.recoveryDiscarded(sid(2), pre, id)
		}
		if n := len(finishesOf(f, id)); n != 0 {
			t.Fatalf("%s: the event recovery ended (%+v) while session 1 had not settled", how, finishesOf(f, id))
		}
		f.markerSettled(1, pre, id)
		if es := finishesOf(f, id); len(es) != 1 || !es[0].Completed {
			t.Fatalf("%s: ends = %+v after session 1 settled, want one completed", how, es)
		}
	}
}

// A recovery that no session awaits any more and has no snapshot_complete heard is still
// judged by the deadline: "received by every awaited session" is not true of nobody.
func TestSettled_NobodyAwaitedStillTimesOut(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	delete(f.m.byID[pre].active.awaited, sid(1))
	f.runWithAlives(2 * f.m.settings.snapshotCompleteTimeout)
	if es := finishesOf(f, r.requestID); len(es) != 1 || es[0].Completed {
		t.Fatalf("ends = %+v, want the recovery failed by the deadline", es)
	}
}

// A session that closes with the marker received but not settled through is no witness of
// the event recovery: its replay may still have been waiting for the subscription's buffer
// and discarded at the close. With nobody else, the recovery ends failed; a close after the
// settlement is a delivery and completes it.
func TestSettled_EventRecoveryClosedBeforeSettlingIsNoDelivery(t *testing.T) {
	for _, settleFirst := range []bool{false, true} {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		r := f.lastSnapshot(pre)
		f.accept(r)
		f.snapshotComplete(1, pre, r.requestID)
		id := f.recoverEvent(pre)
		f.acceptEvent(id)
		f.snapshotCompleteReceived(1, pre, id)
		if settleFirst {
			f.markerSettled(1, pre, id)
			f.close(1)
			if es := finishesOf(f, id); len(es) != 1 || !es[0].Completed || !es[0].Event {
				t.Fatalf("settled then closed: ends = %+v, want one completed event recovery", es)
			}
			continue
		}
		f.close(1)
		es := finishesOf(f, id)
		if len(es) != 1 || es[0].Completed {
			t.Fatalf("closed before settling: ends = %+v, want one failed", es)
		}
		f.markerSettled(1, pre, id) // late: changes nothing
		if got := finishesOf(f, id); len(got) != 1 || got[0].Completed {
			t.Fatalf("a late settlement changed the end: %+v", got)
		}
	}
}

// The unsettled session closes while another settled through it: the other is the witness.
func TestSettled_EventRecoveryClosedUnsettledButAnotherSettledCompletes(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.snapshotComplete(2, pre, r.requestID)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.snapshotCompleteReceived(1, pre, id)
	f.snapshotCompleteReceived(2, pre, id)
	f.markerSettled(1, pre, id)
	f.close(2)
	if es := finishesOf(f, id); len(es) != 1 || !es[0].Completed {
		t.Fatalf("ends = %+v, want one completed through session 1", es)
	}
}

// The absolute deadline is not suspended by the receipts: a request whose receipts are all
// in and whose settlement is withheld ends failed at the maximum recovery time, and a late
// settlement then completes nothing.
func TestSettled_UnsettledRequestEndsFailedAtTheMaximumRecoveryTime(t *testing.T) {
	for _, kind := range []string{"snapshot", "event"} {
		f := withSettings(t, func(s *recoverySettings) { s.maxRecoveryTime = 10 * time.Minute })
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		r := f.lastSnapshot(pre)
		id := r.requestID
		f.accept(r)
		if kind == "event" {
			f.snapshotComplete(1, pre, id)
			f.markerSettled(1, pre, id)
			id = f.recoverEvent(pre)
			f.acceptEvent(id)
		}
		f.snapshotCompleteReceived(1, pre, id)
		f.runWithAlives(10*time.Minute - 2*time.Second)
		if es := finishesOf(f, id); len(es) != 0 {
			t.Fatalf("%s: ended before the maximum time: %+v", kind, es)
		}
		f.runWithAlives(4 * time.Second)
		es := finishesOf(f, id)
		if len(es) != 1 || es[0].Completed {
			t.Fatalf("%s: ends = %+v past the maximum recovery time, want one failed", kind, es)
		}
		f.markerSettled(1, pre, id)
		if got := finishesOf(f, id); len(got) != 1 || got[0].Completed {
			t.Fatalf("%s: a late settlement completed it: %+v", kind, got)
		}
	}
}

// A session closed with the marker received and not settled through, after another session
// was taken out of the recovery for a drop: nothing was delivered, so it ends failed for the
// drop, not as if the closed session had delivered.
func TestSettled_ClosedUnsettledSessionDoesNotCountAsDeliveredAfterADrop(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.snapshotComplete(2, pre, r.requestID)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.snapshotCompleteReceived(1, pre, id)
	f.cat.disabled[pre] = true
	f.m.recoveryDiscarded(sid(2), pre, id)
	f.close(1)
	end := f.expectEnded(id, failedEnd)
	if !errors.Is(end.err, errDiscarded) {
		t.Fatalf("failed for %v, want %v", end.err, errDiscarded)
	}
}

// A settlement whose receipt was ignored (the session's queue reset is under way) is no
// delivery witness: the sole awaited session closing afterwards leaves the event recovery
// failed, not completed.
func TestSettled_ASettlementOfAnIgnoredReceiptIsNoWitness(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.m.session(sid(1)).underway = 1
	f.snapshotCompleteReceived(1, pre, id) // ignored: the queue it came from is replaced
	f.markerSettled(1, pre, id)
	f.close(1)
	es := finishesOf(f, id)
	if len(es) != 1 || es[0].Completed {
		t.Fatalf("ends = %+v, want one failed: no accepted receipt of the session", es)
	}
}

// A late settlement after the reset (receipt ignored while it was under way) does not
// stand in for the receipt either.
func TestSettled_ASettlementWithoutAnAcceptedReceiptRecordsNothing(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.markerSettled(1, pre, id) // no receipt at all
	if es := finishesOf(f, id); len(es) != 0 {
		t.Fatalf("a settlement alone ended the recovery: %+v", es)
	}
	f.close(1)
	if es := finishesOf(f, id); len(es) != 1 || es[0].Completed {
		t.Fatalf("ends = %+v, want one failed", es)
	}
}

// A settlement that came before any accepted receipt is not kept: the receipt arriving
// later does not complete the recovery without a settlement of its own.
func TestSettled_ASettlementBeforeTheReceiptIsNotKept(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.markerSettled(1, pre, id) // its receipt was ignored
	f.snapshotCompleteReceived(1, pre, id)
	if es := finishesOf(f, id); len(es) != 0 {
		t.Fatalf("the receipt completed the recovery on a stale settlement: %+v", es)
	}
	f.markerSettled(1, pre, id)
	if es := finishesOf(f, id); len(es) != 1 || !es[0].Completed {
		t.Fatalf("ends = %+v, want one completed", es)
	}
}

// A session that closes with the marker received but not settled through is no witness of
// the snapshot recovery either: its replay may still have been waiting for the
// subscription's buffer and discarded at the close. With nobody else the recovery ends
// without completing, the producer stays down; a close after the settlement is a delivery
// and completes it.
func TestSettled_SnapshotRecoveryClosedBeforeSettlingIsNoDelivery(t *testing.T) {
	for _, settleFirst := range []bool{false, true} {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		r := f.lastSnapshot(pre)
		f.accept(r)
		f.snapshotCompleteReceived(1, pre, r.requestID)
		if settleFirst {
			f.markerSettled(1, pre, r.requestID)
			f.close(1)
			if es := finishesOf(f, r.requestID); f.isDown(pre) || len(es) != 1 || !es[0].Completed {
				t.Fatalf("settled then closed: down=%v ends=%+v, want one completed", f.isDown(pre), es)
			}
			continue
		}
		f.close(1)
		es := finishesOf(f, r.requestID)
		if len(es) != 1 || es[0].Completed {
			t.Fatalf("closed before settling: ends = %+v, want one that did not complete", es)
		}
		if !f.isDown(pre) {
			t.Fatal("the producer came up for a replay nothing witnessed")
		}
		f.markerSettled(1, pre, r.requestID) // late: changes nothing
		if got := finishesOf(f, r.requestID); len(got) != 1 || got[0].Completed {
			t.Fatalf("a late settlement changed the end: %+v", got)
		}
	}
}

// One session delivered (received, settled, closed); the last one closes after only the
// receipt. The first is the witness: the recovery completes. The order of the two closes does
// not matter.
func TestSettled_SnapshotRecoveryAnEarlierSettledCloseStillWitnesses(t *testing.T) {
	for _, settledFirst := range []bool{true, false} {
		f := newFeed(t)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.alive(pre)
		r := f.lastSnapshot(pre)
		f.accept(r)
		f.snapshotComplete(1, pre, r.requestID)
		f.snapshotCompleteReceived(2, pre, r.requestID)
		if settledFirst {
			f.close(1)
			f.close(2)
		} else {
			f.close(2)
			f.close(1)
		}
		if es := finishesOf(f, r.requestID); f.isDown(pre) || len(es) != 1 || !es[0].Completed {
			t.Fatalf("settledFirst=%v: down=%v ends=%+v, want one completed through session 1", settledFirst, f.isDown(pre), es)
		}
	}
}

// Two sessions took the marker and neither settled; both close: nobody delivered, the
// recovery does not complete.
func TestSettled_SnapshotRecoveryEveryReceiverClosesUnsettled(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotCompleteReceived(1, pre, r.requestID)
	f.snapshotCompleteReceived(2, pre, r.requestID)
	f.close(1)
	if n := len(finishesOf(f, r.requestID)); n != 0 {
		t.Fatalf("the recovery ended while session 2 was awaited: %d ends", n)
	}
	f.close(2)
	if es := finishesOf(f, r.requestID); len(es) != 1 || es[0].Completed || !f.isDown(pre) {
		t.Fatalf("ends = %+v down=%v, want one that did not complete and a producer still down", es, f.isDown(pre))
	}
}

// The delay check brings a producer up when nothing is late and nothing is missing, but not
// while a recovery of it is active: a session that has the marker and has not settled through
// it still holds the producer down, and its settlement completes the recovery and tells it up
// once, with the cause of the completion.
func TestSettled_DelayStabilizationDoesNotBringUpWhileARecoveryAwaitsASettlement(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	// only session 1 is late: the gap is its lane's alone, and the recovery goes to both
	f.live(1, pre, lateBy)
	f.live(2, pre, time.Second)
	f.advance(10 * time.Millisecond)
	for range 3 {
		f.clock.advance(time.Second)
		f.live(1, pre, lateBy)
		f.live(2, pre, time.Second)
		f.m.tick()
	}
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second)
	f.live(2, pre, time.Second)
	f.advance(10 * time.Millisecond)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.snapshotCompleteReceived(2, pre, r.requestID) // receipt, no settlement
	f.close(1)
	for range 3 {
		f.advance(time.Second)
		f.live(2, pre, time.Second)
		f.m.tick()
	}
	expectDown(t, f, pre, true, "the delay check must not bring it up before session 2 settled")
	f.markerSettled(2, pre, r.requestID)
	expectDown(t, f, pre, false, "up once the last awaited session settled")
	if es := finishesOf(f, r.requestID); len(es) != 1 || !es[0].Completed {
		t.Fatalf("ends = %+v, want one completed", es)
	}
	expect(t, f.lastStatus(pre).cause, causeRecoveryCompleted, "cause of the completion")
}

// A snapshot recovery that every awaited session took but one has not settled through is
// bound by the maximum recovery time while the producer is disabled, as an event recovery
// is: it ends failed, with its end told, and the producer is not left with it for ever.
func TestSettled_AnUnsettledSnapshotRecoveryEndsAtTheMaximumTimeWhileTheProducerIsDisabled(t *testing.T) {
	f := withSettings(t, func(s *recoverySettings) { s.maxRecoveryTime = 10 * time.Minute })
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	id := r.requestID
	f.accept(r)
	f.snapshotCompleteReceived(1, pre, id) // taken, not settled through
	f.cat.setDisabled(pre, true)
	f.runWithAlives(10*time.Minute - 2*time.Second)
	if es := finishesOf(f, id); len(es) != 0 {
		t.Fatalf("ended before the maximum time: %+v", es)
	}
	f.runWithAlives(4 * time.Second)
	if es := finishesOf(f, id); len(es) != 1 || es[0].Completed {
		t.Fatalf("ends = %+v past the maximum recovery time with the producer disabled, want one failed", es)
	}
}

// Three sessions await an event recovery: one settles through it and closes (it delivered), one
// closes unsettled, and the last takes it out as not delivered because the producer was
// disabled while it arrived. What the first delivered stands: the recovery completes, it does
// not fail for the drop.
func TestSettled_ADropOfTheLastAwaitedSessionAfterAnotherDeliveredAndClosedCompletes(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.open(3, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	for _, s := range []int{1, 2, 3} {
		f.snapshotComplete(s, pre, r.requestID)
	}
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	for _, s := range []int{2, 3} { // session 1 never gets it: its replay is dropped
		f.snapshotCompleteReceived(s, pre, id)
	}
	f.markerSettled(2, pre, id)
	f.close(2) // delivered
	f.close(3) // closed unsettled
	if es := finishesOf(f, id); len(es) != 0 {
		t.Fatalf("ended while session 1 was still awaited: %+v", es)
	}
	f.cat.disabled[pre] = true
	f.m.recoveryDiscarded(sid(1), pre, id)
	if es := finishesOf(f, id); len(es) != 1 || !es[0].Completed || !es[0].Event {
		t.Fatalf("ends = %+v, want one completed event recovery through session 2", es)
	}
}
