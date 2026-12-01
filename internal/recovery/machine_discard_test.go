package recovery

import (
	"errors"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// A recovery whose messages a session dropped because the client had the producer disabled
// did not reach the client: when it ends for that session, its gaps stay, its checkpoint
// stays, and the producer is asked for again once it can be. It is no failure.

// liveRecoveryInFlight is a session whose channel was lost and bound again, with the live
// producer's recovery in flight; the live producer is down for the channel.
func liveRecoveryInFlight(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := upWith(t, all)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery of the live producer in flight")
	}
	return f, f.lastSnapshot(live)
}

func (f *feed) laneGap(n, p int) bool {
	return f.m.session(sid(n)).lane(p).gap != nil
}

// expectNotDelivered checks what the end of a recovery that did not reach the session leaves.
func (f *feed) expectNotDelivered(checkpoint time.Time) {
	f.t.Helper()
	expect(f.t, f.inFlight(live), 0, "the live recovery in flight")
	expect(f.t, f.laneGap(1, live), true, "the session's gap")
	got, _ := f.checkpoint(1, live)
	expectTime(f.t, got, checkpoint, "the session's checkpoint of the live producer")
	expectDown(f.t, f, live, true, "the live producer")
	expect(f.t, f.m.counters.failed, 0, "recoveries counted as failed")
	expect(f.t, f.m.byID[live].failures, 0, "failures in a row")
	expect(f.t, f.m.byID[live].retryAt, time.Duration(0), "backoff")
}

// untilReasked runs on, with alives, until a second request of the live producer goes out; the
// seconds that took, -1 for none within the limit.
func (f *feed) untilReasked(first snapshotRequest, limit time.Duration) int {
	for s := 1; s <= int(limit/time.Second); s++ {
		f.runWithAlives(time.Second)
		if f.lastSnapshot(live).requestID != first.requestID {
			return s
		}
	}
	return -1
}

func TestDiscard_MarkerWhileDisabledEndsTheAttemptKeepsTheGapAndIsAskedAgainOnceEnabled(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	before, _ := f.checkpoint(1, live)
	f.accept(r)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.snapshotComplete(1, live, r.requestID)
	f.expectNotDelivered(before)
	f.runWithAlives(time.Minute)
	expectCalls(t, f, live, 2, "recoveries asked for while the producer is disabled (the first, and the one of the channel)")

	delete(f.cat.disabled, live)
	if s := f.untilReasked(r, time.Minute); s < 0 || s > 30 {
		t.Fatalf("the recovery was asked again after %d s of enabling, want within 30", s)
	}
	expectDown(t, f, live, true, "the live producer while the second recovery is in flight")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the second recovery completed")
	expect(t, f.laneGap(1, live), false, "the session's gap once it did")
}

func TestDiscard_DisabledDuringTheRecoveryAndEnabledBeforeTheMarkerIsTheSame(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	before, _ := f.checkpoint(1, live)
	f.accept(r)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	delete(f.cat.disabled, live)
	f.snapshotComplete(1, live, r.requestID)
	// enabled, and its alive recent: it is asked for again at once
	if f.lastSnapshot(live).requestID == r.requestID {
		t.Fatal("the recovery was not asked again")
	}
	expect(t, f.laneGap(1, live), true, "the session's gap while the second recovery is in flight")
	got, _ := f.checkpoint(1, live)
	expectTime(t, got, before, "the session's checkpoint of the live producer")
	expectDown(t, f, live, true, "the live producer")
	expect(t, f.m.counters.failed, 0, "recoveries counted as failed")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the second recovery completed")
}

func TestDiscard_RecoveryNeverDiscardedCompletesAsBefore(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	f.complete(r, 1)
	expectDown(t, f, live, false, "the live producer")
	expect(t, f.laneGap(1, live), false, "the session's gap")
	expectCalls(t, f, live, 2, "recoveries asked for")
}

// A recovery of a producer that was never up because of it does not make it recovered either:
// the first recovery that reached no one leaves the producer as never recovered.
func TestDiscard_FirstRecoveryNobodyReceivedLeavesTheProducerNeverRecovered(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.complete(r, 1)
	expect(t, f.m.byID[live].everRecovered, false, "the live producer recovered")
	expect(t, f.laneGap(1, live), true, "the session's gap")
}

// Two sessions await one recovery and one of them dropped it: only that session keeps its gap.
func TestDiscard_OnlyTheSessionThatDiscardedKeepsItsGap(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(5 * time.Second)
	f.m.connectionDown()
	f.m.connectionUp()
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	f.snapshotComplete(1, live, r.requestID)
	f.snapshotComplete(2, live, r.requestID)
	expect(t, f.laneGap(1, live), false, "session 1's gap")
	expect(t, f.laneGap(2, live), true, "session 2's gap")
	expectDown(t, f, live, true, "the live producer")
	cp1, _ := f.checkpoint(1, live)
	cp2, _ := f.checkpoint(2, live)
	expect(t, cp1.After(cp2), true, "session 1's checkpoint moved on and session 2's did not")
}

// A gap of the producer's own (it fell silent) covers every session: the session that dropped
// the recovery keeps one of its own.
func TestDiscard_ProducerGapIsKeptAsTheSessionsOwnGap(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(time.Second)
	f.advance(25 * time.Second) // the live producer falls silent
	expectDown(t, f, live, true, "the silent live producer")
	f.alive(live)
	r := f.lastSnapshot(live)
	if f.m.byID[live].gap == nil {
		t.Fatal("the producer has no gap of its own")
	}
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.complete(r, 1)
	expect(t, f.m.byID[live].gap == nil, true, "the producer's gap, covered")
	expect(t, f.laneGap(1, live), true, "the session's gap of its own")
	expectDown(t, f, live, true, "the live producer")
}

func TestDiscard_ReportOfAnotherRequestOrAnUnknownSessionChangesNothing(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	f.m.recoveryDiscarded(sid(1), live, r.requestID+100)
	f.m.recoveryDiscarded(sid(9), live, r.requestID)
	f.m.recoveryDiscarded(sid(1), live, 0)
	f.m.recoveryDiscarded(sid(1), 99, r.requestID)
	f.complete(r, 1)
	expectDown(t, f, live, false, "the live producer")
}

// An event recovery whose messages a session dropped ends as failed, once, with the reason; the
// client's outcome says it did not complete.
func TestDiscard_EventRecoveryWhoseMessagesWereDroppedEndsFailed(t *testing.T) {
	f := upWith(t, all)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, id)
	f.snapshotComplete(1, live, id)
	end := f.expectEnded(id, types.RecoveryStatusFailed)
	expect(t, errors.Is(end.err, errDiscarded), true, "the reason")
	expect(t, f.m.counters.eventAbandoned, 1, "event recoveries given up")
}

func TestDiscard_EventRecoveryNeverDiscardedCompletes(t *testing.T) {
	f := upWith(t, all)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.snapshotComplete(1, live, id)
	f.expectEnded(id, types.RecoveryStatusCompleted)
}

// The client's pending recovery start is covered by a recovery that reached the client. One that
// a session dropped leaves it: the next recovery still starts from it.
func TestDiscard_ClientRecoveryStartIsKeptWhenTheRecoveryWasDropped(t *testing.T) {
	for _, discarded := range []bool{false, true} {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.m.rewind(live, f.now().Add(-time.Hour))
		if f.m.byID[live].rewind == nil {
			t.Fatal("no recovery start of the client is pending")
		}
		f.m.channelLost(sid(1))
		f.m.channelReopened(sid(1))
		f.alive(live)
		r := f.lastSnapshot(live)
		f.cat.disabled[live] = discarded
		if discarded {
			f.m.recoveryDiscarded(sid(1), live, r.requestID)
		}
		f.complete(r, 1)
		expect(t, f.m.byID[live].rewind != nil, discarded, "the client's recovery start still pending")
	}
}

// laneGapFrom is where the session's gap of the producer starts.
func (f *feed) laneGapFrom(n, p int) time.Time {
	f.t.Helper()
	l := f.m.session(sid(n)).lane(p)
	if l == nil || l.gap == nil {
		f.t.Fatalf("session %d has no gap of producer %d", n, p)
	}
	return l.gap.from
}

// A session that dropped a recovery is left with a gap that asks for it again, whether or not
// any gap of its own or of the producer's was open: only the first session lost its channel,
// both await the recovery, the first takes it and the second drops it.
func TestDiscard_SessionWithNoGapOfItsOwnIsLeftOneFromTheStartOfTheRecovery(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(5 * time.Second)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	r := f.lastSnapshot(live)
	a := f.m.byID[live].active
	if a == nil || !a.awaited[sid(1)] || !a.awaited[sid(2)] {
		t.Fatal("the recovery does not await both sessions")
	}
	if f.m.byID[live].gap != nil || f.laneGap(2, live) {
		t.Fatal("a gap is open that the scenario does not want")
	}
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	f.snapshotComplete(2, live, r.requestID)
	expect(t, f.laneGap(1, live), false, "session 1's gap, which the recovery closed")
	expect(t, f.laneGap(2, live), true, "session 2's gap, which the recovery did not close")
	expectTime(t, f.laneGapFrom(2, live), r.after, "where session 2's gap starts")
	expectDown(t, f, live, true, "the live producer")
	expect(t, f.m.counters.failed, 0, "recoveries counted as failed")

	delete(f.cat.disabled, live)
	if s := f.untilReasked(r, time.Minute); s < 0 {
		t.Fatal("the recovery was not asked again once the producer was enabled")
	}
	again := f.lastSnapshot(live)
	expectTime(t, again.after, r.after, "where the second recovery starts")
}

// A session drops the snapshot and its marker while the producer is disabled, then loses its
// channel before the other session's marker: the loss opens a newer gap of its own, and the
// older start of the producer's gap, which the recovery covered, is not replaced by it.
func TestDiscard_ChannelLossAfterTheDropDoesNotEraseTheOlderGap(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(time.Second)
	f.advance(25 * time.Second)
	f.alive(live)
	r := f.lastSnapshot(live)
	producerFrom := f.m.byID[live].gap.from
	f.live(1, live, 0)
	f.accept(r)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.snapshotComplete(1, live, r.requestID)
	f.m.channelLost(sid(1))
	if !f.laneGapFrom(1, live).After(producerFrom) {
		t.Fatal("the loss did not open a newer gap")
	}
	f.snapshotComplete(2, live, r.requestID)
	if f.inFlight(live) != 0 {
		t.Fatal("the recovery did not end")
	}
	expect(t, !f.laneGapFrom(1, live).After(producerFrom), true, "session 1's gap starts no later than the producer's")
}

// A session that took a recovery's snapshot while the producer was enabled and drops only a
// duplicate of the marker, once disabled, has the recovery: nothing is discarded.
func TestDiscard_DuplicateMarkerAfterTheFirstDoesNotInvalidateTheSnapshot(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(5 * time.Second)
	f.m.connectionDown()
	f.m.connectionUp()
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID) // the duplicate
	expect(t, len(f.m.byID[live].active.discarded), 0, "sessions that dropped the recovery")
	delete(f.cat.disabled, live)
	f.snapshotComplete(2, live, r.requestID)
	expect(t, f.laneGap(1, live), false, "session 1's gap, closed by the snapshot it received")
	expectDown(t, f, live, false, "the live producer")
}

func TestDiscard_DuplicateMarkerOfAnEventRecoveryDoesNotFailIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.snapshotComplete(1, live, id)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, id)
	f.snapshotComplete(2, live, id)
	f.expectEnded(id, types.RecoveryStatusCompleted)
}

// The one session that dropped a recovery closes: the others received what it carried, so a
// rewind the client set is covered.
func TestDiscard_ClosedSessionThatDroppedLeavesNoRewindPending(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.m.rewind(live, f.now().Add(-time.Hour))
	if f.m.byID[live].rewind == nil {
		t.Fatal("no recovery start of the client is pending")
	}
	f.m.connectionDown()
	f.m.connectionUp()
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	f.close(2)
	f.snapshotComplete(1, live, r.requestID)
	expect(t, f.m.byID[live].rewind == nil, true, "the client's recovery start, covered")
}

func TestDiscard_ClosedSessionThatDroppedAnEventRecoveryDoesNotFailIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.m.recoveryDiscarded(sid(2), live, id)
	f.close(2)
	f.snapshotComplete(1, live, id)
	f.expectEnded(id, types.RecoveryStatusCompleted)
}

// A full snapshot is asked for from the zero time: the session that dropped it is left with
// a gap that asks for everything again.
func TestDiscard_DroppedFullSnapshotLeavesAGapFromTheBeginning(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(live)
	r := f.lastSnapshot(live)
	if !r.after.IsZero() {
		t.Fatal("the first recovery is not a full snapshot")
	}
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	f.snapshotComplete(2, live, r.requestID)
	expect(t, f.laneGapFrom(2, live).IsZero(), true, "session 2's gap starts from the beginning")
}
