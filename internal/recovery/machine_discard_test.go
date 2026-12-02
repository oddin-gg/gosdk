package recovery

import (
	"errors"
	"fmt"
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
	f.lost(1)
	f.reopened(1)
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
	f.snapshotComplete(1, live, r.requestID) // no longer awaited: nothing
	f.runWithAlives(2 * time.Second)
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
	f.connectionDown()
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
	producerFrom := f.m.byID[live].gap.from
	covers := f.m.byID[live].active.covers
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.complete(r, 1)
	expect(t, f.m.byID[live].gap == nil, true, "the producer's gap, covered")
	expect(t, f.laneGap(1, live), true, "the session's gap of its own")
	expectTime(t, f.laneGapFrom(1, live), earlierOf(r.after, producerFrom), "where the session's gap starts")
	expect(t, f.m.session(sid(1)).lane(live).gap.seq > covers, true, "the gap's number is later than what the recovery covers")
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

// The client's pending recovery start is consumed by the recovery that took it in, whether the
// recovery reached the client or a session dropped it. When it was dropped, the start is not
// lost: the session's gap, which asks for the recovery again, starts where the recovery did, and
// the recovery started from the client's start.
func TestDiscard_ClientRecoveryStartIsTakenIntoTheSessionsGapWhenTheRecoveryWasDropped(t *testing.T) {
	for _, discarded := range []bool{false, true} {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		start := f.now().Add(-time.Hour)
		f.m.rewind(live, start, f.stamp())
		if f.m.byID[live].rewind == nil {
			t.Fatal("no recovery start of the client is pending")
		}
		f.lost(1)
		f.reopened(1)
		f.alive(live)
		r := f.lastSnapshot(live)
		f.cat.disabled[live] = discarded
		if discarded {
			f.m.recoveryDiscarded(sid(1), live, r.requestID)
		}
		f.complete(r, 1)
		expect(t, f.m.byID[live].rewind == nil, true, "the client's recovery start, covered")
		expect(t, f.laneGap(1, live), discarded, "the session's gap")
		if discarded {
			// the gap starts where the recovery did, which took the client's start in
			expectTime(t, f.laneGapFrom(1, live), r.after, "where the gap starts")
			expect(t, !f.laneGapFrom(1, live).After(start), true, "the gap starts no later than the client's start")
		}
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
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	a := f.m.byID[live].active
	if a == nil || !a.awaited[sid(1)] || !a.awaited[sid(2)] {
		t.Fatal("the recovery does not await both sessions")
	}
	if f.m.byID[live].gap != nil || f.laneGap(2, live) {
		t.Fatal("a gap is open that the scenario does not want")
	}
	covers := a.covers
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	expect(t, f.laneGap(2, live), true, "session 2's gap, at the report")
	expect(t, f.m.session(sid(2)).lane(live).gap.seq > covers, true, "the gap's number is later than what the recovery covers")
	f.snapshotComplete(2, live, r.requestID) // no longer awaited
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
	f.lost(1)
	f.snapshotComplete(2, live, r.requestID)
	if f.inFlight(live) != 0 {
		t.Fatal("the recovery did not end")
	}
	expect(t, !f.laneGapFrom(1, live).After(producerFrom), true, "session 1's gap starts no later than the producer's")
}

// A session that took a recovery's snapshot while the producer was enabled and drops only a
// duplicate of the marker, once disabled, has the recovery: nothing is discarded, and the
// enable asks for the disabled period alone.
func TestDiscard_DuplicateMarkerAfterTheFirstDoesNotInvalidateTheSnapshot(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(5 * time.Second)
	f.connectionDown()
	f.m.connectionUp()
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID) // the duplicate
	f.snapshotComplete(2, live, r.requestID)
	expect(t, f.laneGap(1, live), false, "session 1's gap, closed by the snapshot it received")
	expect(t, f.inFlight(live), 0, "the recovery in flight")
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1, 2)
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

// The duplicate does not take the session out: with the other session dropping the recovery
// next, the one that has it still completes it.
func TestDiscard_EventRecoveryThatOneSessionHasAndTheOtherDroppedCompletes(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		f := newFeed(t)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.bothUp(1, 2)
		id := f.recoverEvent(live)
		f.acceptEvent(id)
		f.snapshotComplete(1, live, id)
		f.cat.disabled[live] = true
		if duplicate {
			f.m.recoveryDiscarded(sid(1), live, id)
		}
		f.m.recoveryDiscarded(sid(2), live, id)
		f.expectEnded(id, types.RecoveryStatusCompleted)
	}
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
	f.m.rewind(live, f.now().Add(-time.Hour), f.stamp())
	if f.m.byID[live].rewind == nil {
		t.Fatal("no recovery start of the client is pending")
	}
	f.connectionDown()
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

// A lane whose gap carries a pending reset's mark, a reset's mark and a loss: the gap that
// asks for the dropped recovery again is no longer a pending reset's, and keeps the rest.
func TestDiscard_LaneGapOfAPendingResetBecomesARealOneAndKeepsTheOtherMarks(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	l := f.m.session(sid(1)).lane(live)
	start := f.now().Add(-time.Minute)
	l.gap = f.m.openGap(nil, start, true, causeStarting)
	l.gap.afterReset = true
	l.hasLoss, l.lossFrom = true, start
	covers := f.m.byID[live].active.covers
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	g := l.gap
	if g == nil {
		t.Fatal("no gap")
	}
	expect(t, g.pendingReset, false, "the gap is a pending reset's")
	expect(t, g.afterReset, true, "the gap's reset mark")
	expect(t, l.hasLoss, true, "the loss")
	expectTime(t, l.lossFrom, start, "where the loss began")
	expectTime(t, g.from, earlierOf(r.after, start), "where the gap starts")
	expect(t, g.seq > covers, true, "the gap's number is later than what the recovery covers")
}

// A full snapshot is asked for from now less the initial snapshot interval when one is set: the
// gap of the session that dropped it starts there, not at the zero time.
func TestDiscard_DroppedFirstRecoveryWithAnInitialSnapshotIntervalStartsWhereItDid(t *testing.T) {
	s := defaultSettings()
	s.initialSnapshot = 30 * time.Minute
	f := newFeedWith(t, s, statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(live)
	r := f.lastSnapshot(live)
	if r.after.IsZero() {
		t.Fatal("the recovery is a full snapshot")
	}
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	expectTime(t, f.laneGapFrom(2, live), r.after, "where session 2's gap starts")
}

// The producer's own gap, older than the recovery window, is covered by a recovery that
// asks from the window's floor; a lane with a newer gap that dropped it keeps the exact
// older start, not the floor.
func TestDiscard_CoveredProducerGapOlderThanTheWindowIsKeptExactlyByTheSessionThatDropped(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(time.Second)
	old := f.now().Add(-4 * 24 * time.Hour)
	f.m.byID[live].gap = f.m.openGap(nil, old, false, causeStarting)
	f.m.session(sid(2)).lane(live).gap = f.m.openGap(nil, f.now().Add(-time.Hour), false, causeStarting)
	f.m.markDown(f.m.byID[live], causeAliveIntervalViolation)
	f.alive(live)
	r := f.lastSnapshot(live)
	floor, _ := f.m.windowStart(f.m.byID[live])
	expectTime(t, r.after, floor.Add(windowEdgeMargin), "where the request starts")
	expect(t, r.after.After(old), true, "the request starts after the older gap")
	f.accept(r)
	f.snapshotComplete(1, live, r.requestID)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	expectTime(t, f.laneGapFrom(2, live), old, "where session 2's gap starts")
	f.snapshotComplete(2, live, r.requestID)
	expect(t, f.m.byID[live].gap == nil, true, "the producer's gap, covered")
	expectTime(t, f.laneGapFrom(2, live), old, "where session 2's gap starts once the recovery ended")
}

// What a recovery does when nothing awaits it any more is the same whatever ended the wait.
// The net's recovery is dropped for a disabled producer, the net's reset is cancelled, the
// marker never comes, and the request is never answered or times out: the range is asked
// again once the producer is enabled.
func TestDiscard_NetRecoveryDroppedWhileDisabledIsAskedAgainWhateverEndsIt(t *testing.T) {
	for _, how := range []string{"accepted", "timed out", "refused"} {
		t.Run(how, func(t *testing.T) {
			f := netWithResetPending(t)
			r := f.lastSnapshot(live)
			f.cat.disabled[live] = true
			f.advance(time.Second) // the tick cancels the reset that waits for a disabled producer
			expect(t, f.m.session(sid(1)).pending == nil, true, "the pending reset")
			f.m.recoveryDiscarded(sid(1), live, r.requestID)
			expect(t, f.laneGap(1, live), true, "the session's gap at the report")
			switch how {
			case "accepted":
				f.accept(r)
			case "timed out":
				f.advance(10 * time.Minute)
			case "refused":
				f.refuse(r)
			}
			delete(f.cat.disabled, live)
			asked := len(f.snapshots(live))
			f.runWithAlives(2 * time.Minute)
			if len(f.snapshots(live)) <= asked {
				t.Fatal("the range was not asked for again")
			}
			expect(t, !f.laneGapFrom(1, live).After(r.after), true, "the gap starts no later than the recovery")
			expectDown(t, f.feed, live, true, "the live producer until the second recovery completes")
			f.complete(f.lastSnapshot(live), 1)
			expectDown(t, f.feed, live, false, "the live producer once it completed")
		})
	}
}

// A takes the only gap and closes, B dropped the recovery before the API answered: the recovery
// awaits nobody and is still in flight. It ends by B's marker, which says the API took it, or
// by its deadline at an enabled tick; either way B's range is asked again and the producer is
// not reported up until that completes.
func TestDiscard_SessionHoldingTheOnlyGapClosesAndTheOtherDroppedTheRecovery(t *testing.T) {
	for _, how := range []string{"marker", "timeout"} {
		t.Run(how, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.bothUp(1, 2)
			f.advance(5 * time.Second)
			f.lost(1)
			f.reopened(1)
			f.alive(live)
			r := f.lastSnapshot(live)
			f.cat.disabled[live] = true
			f.m.recoveryDiscarded(sid(2), live, r.requestID)
			f.close(1)
			expect(t, f.inFlight(live), r.requestID, "the recovery in flight once nobody awaits it, unanswered")
			completed := fmt.Sprintf("Recovery %d of producer %d completed", r.requestID, live)
			timedOut := fmt.Sprintf("Recovery %d of producer %d failed, no snapshot complete", r.requestID, live)
			asked := len(f.snapshots(live))
			if how == "marker" {
				f.snapshotComplete(2, live, r.requestID)
				expect(t, f.inFlight(live), 0, "the recovery in flight after the marker")
				delete(f.cat.disabled, live)
			} else {
				delete(f.cat.disabled, live)
				f.runWithAlives(f.m.settings.snapshotCompleteTimeout + 10*time.Second)
			}
			expect(t, f.logCount(completed), map[string]int{"marker": 1, "timeout": 0}[how], "the recovery ended as completed")
			expect(t, f.logCount(timedOut), map[string]int{"marker": 0, "timeout": 1}[how], "the recovery ended as timed out")
			expect(t, f.laneGap(2, live), true, "session 2's gap")
			expect(t, !f.laneGapFrom(2, live).After(r.after), true, "session 2's gap starts no later than the recovery")
			expectDown(t, f, live, true, "the live producer")
			f.runWithAlives(2 * time.Minute)
			if len(f.snapshots(live)) <= asked {
				t.Fatal("the range was not asked for again")
			}
			expectTime(t, f.lastSnapshot(live).after, r.after, "where the second recovery starts")
			expectDown(t, f, live, true, "the live producer while the second recovery is in flight")
			f.complete(f.lastSnapshot(live), 2)
			expectDown(t, f, live, false, "the live producer once it completed")
		})
	}
}

// The producer is up while the net asks for its recovery, is disabled while the snapshot
// arrives and enabled before the marker: it is down until a recovery has reached the session.
func TestDiscard_ProducerUpDuringANetPreflightIsDownOnceItsSnapshotWasDropped(t *testing.T) {
	f := netWithResetPending(t)
	r := f.lastSnapshot(live)
	expectDown(t, f.feed, live, false, "the live producer during the preflight")
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.expectNotMade(1, live, "the drop")
	delete(f.cat.disabled, live)
	f.snapshotComplete(1, live, r.requestID)
	f.advance(time.Second)
	expectDown(t, f.feed, live, true, "the live producer after its snapshot was dropped")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "the cause: the disabled period, which the drop's gap joined")
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f.feed, live, true, "the live producer while the second recovery is in flight")
	if f.lastSnapshot(live).requestID == r.requestID {
		t.Fatal("no second recovery was asked for")
	}
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f.feed, live, false, "the live producer once the second recovery completed")
}

// A producer that is up and enabled when the report is handled (the client enabled it again
// before the machine got to it) is put down at once, not at the next tick. The reset that
// asked for the dropped recovery is cancelled as when the session has what it sent: with the
// net's backoff, and, with no producer it asked for disabled, neither counted nor warned.
func TestDiscard_EnabledProducerIsPutDownAtTheReport(t *testing.T) {
	f := netWithResetPending(t)
	r := f.lastSnapshot(live)
	expectDown(t, f.feed, live, false, "the live producer during the preflight")
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	expectDown(t, f.feed, live, true, "the live producer at the report")
	expect(t, f.lastStatus(live).cause, causeRecoveryDiscarded, "the cause")
	f.expectNotMade(0, 0, "the drop with every producer enabled")
	expect(t, f.m.session(sid(1)).nextResetAt > f.m.mono(), true, "the net's backoff after the cancellation")
}

// A session whose channel is being reset has its recoveries given up and asked for again from
// the reset's gap; a report from it still counts: it is taken out of the recovery and left a gap
// from where the recovery began, which the reset's gap merges with.
func TestDiscard_ReportOfASessionBeingResetStillCounts(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	f.m.session(sid(1)).underway = 1
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	if a := f.m.byID[live].active; a != nil {
		expect(t, a.awaited[sid(1)], false, "the session still awaited")
	}
	expect(t, !f.laneGapFrom(1, live).After(r.after), true, "the session's gap starts no later than the recovery")
}

// twoSessionsWithAnEventRecovery is two sessions with an event recovery of the live producer
// in flight, accepted or not.
func twoSessionsWithAnEventRecovery(t *testing.T, accepted bool) (*feed, int) {
	t.Helper()
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	id := f.recoverEvent(live)
	if accepted {
		f.acceptEvent(id)
	}
	f.cat.disabled[live] = true
	return f, id
}

// An event recovery that no session received is told the same whichever of a drop and a close
// the machine handles first: a session dropped it and the other closed before its marker.
func TestDiscard_EventRecoveryNobodyReceivedFailsWhicheverOfTheDropAndTheCloseComesFirst(t *testing.T) {
	for _, dropFirst := range []bool{true, false} {
		for _, accepted := range []bool{true, false} {
			f, id := twoSessionsWithAnEventRecovery(t, accepted)
			if dropFirst {
				f.m.recoveryDiscarded(sid(1), live, id)
				f.close(2)
			} else {
				f.close(2)
				f.m.recoveryDiscarded(sid(1), live, id)
			}
			if len(f.endsOf(id)) == 0 {
				// the API's answer is what ends it, when nothing awaited is left and it has not answered
				f.acceptEvent(id)
			}
			end := f.expectEnded(id, types.RecoveryStatusFailed)
			expect(t, errors.Is(end.err, errDiscarded), true, "the reason")
		}
	}
}

// A session that had the event recovery and closed delivered it: a drop of the other session
// does not fail it, whichever comes first.
func TestDiscard_EventRecoveryOneSessionHadAndClosedCompletesWhicheverOfTheDropAndTheCloseComesFirst(t *testing.T) {
	for _, dropFirst := range []bool{true, false} {
		f, id := twoSessionsWithAnEventRecovery(t, true)
		delete(f.cat.disabled, live)
		f.snapshotComplete(2, live, id)
		f.cat.disabled[live] = true
		if dropFirst {
			f.m.recoveryDiscarded(sid(1), live, id)
			f.close(2)
		} else {
			f.close(2)
			f.m.recoveryDiscarded(sid(1), live, id)
		}
		f.expectEnded(id, types.RecoveryStatusCompleted)
	}
}

// The only session left awaited closes before the API answered an event recovery the other
// session dropped; that session's marker then says the API took it, and with nobody awaited and
// nobody who had it, it ends at once as failed for the drop, not at its deadline. A late answer
// of the API ends nothing more.
func TestDiscard_MarkerOfADroppedEventRecoveryAfterTheLastWaiterClosedEndsItAsFailed(t *testing.T) {
	f, id := twoSessionsWithAnEventRecovery(t, false)
	f.m.recoveryDiscarded(sid(1), live, id)
	f.close(2)
	f.expectNotEnded(id)
	f.snapshotComplete(1, live, id)
	end := f.expectEnded(id, types.RecoveryStatusFailed)
	expect(t, errors.Is(end.err, errDiscarded), true, "the reason")
	f.acceptEvent(id)
	expect(t, len(f.endsOf(id)), 1, "outcomes of the event recovery")
}

// The marker of a session that dropped an event recovery says the API took the request: a
// refusal that comes after it does not end the recovery for the session that has it.
func TestDiscard_MarkerOfASessionThatDroppedAnEventRecoveryIsTheApiAcceptingIt(t *testing.T) {
	f, id := twoSessionsWithAnEventRecovery(t, false)
	f.m.recoveryDiscarded(sid(1), live, id)
	f.snapshotComplete(1, live, id)
	f.refuseEvent(id)
	f.expectNotEnded(id)
	delete(f.cat.disabled, live)
	f.snapshotComplete(2, live, id)
	f.expectEnded(id, types.RecoveryStatusCompleted)
}

// The only session awaited dropped a recovery the API has not answered yet: its marker is still
// what says the API took the request, so the recovery, which awaits nobody, ends then, with
// no failure and the gap still open, instead of waiting for its deadline.
func TestDiscard_MarkerOfTheOnlySessionThatDroppedANotYetAcceptedRecoveryEndsIt(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	checkpoint, _ := f.checkpoint(1, live)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	expect(t, f.inFlight(live), r.requestID, "the recovery in flight before its marker")
	f.snapshotComplete(1, live, r.requestID)
	f.expectNotDelivered(checkpoint)
	expect(t, f.m.counters.timedOut, 0, "recoveries timed out")
}

// With two sessions, the one that dropped a recovery sends its marker before the API has
// answered, and the API then refuses: the marker said it took the request, so the refusal
// ends nothing, and the other session's marker completes the recovery.
func TestDiscard_MarkerOfASessionThatDroppedARecoveryIsTheApiAcceptingIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(5 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	f.snapshotComplete(2, live, r.requestID)
	f.refuse(r)
	expect(t, f.inFlight(live), r.requestID, "the recovery in flight after the refusal")
	f.snapshotComplete(1, live, r.requestID)
	expect(t, f.inFlight(live), 0, "the recovery in flight once the other session has it")
	expect(t, f.m.counters.failed, 0, "recoveries counted as failed")
	expect(t, f.laneGap(1, live), false, "session 1's gap")
	expect(t, f.laneGap(2, live), true, "session 2's gap")
}

// A recovery that ends early because its last session dropped it may still have messages on
// their way to that session. They are queued ahead of the replacement's snapshot_complete, so
// they put off the replacement's deadline as those of a recovery that failed do.
func TestDiscard_MessagesOfTheDroppedRecoveryStillPutOffTheReplacementsDeadline(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	f.accept(r)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	f.runWithAlives(time.Second)
	expect(t, f.inFlight(live), 0, "the dropped recovery in flight")
	delete(f.cat.disabled, live)
	if s := f.untilReasked(r, time.Minute); s < 0 {
		t.Fatal("the recovery was not asked again")
	}
	second := f.lastSnapshot(live)
	f.accept(second)
	f.runWithAlives(f.m.settings.snapshotCompleteTimeout - 30*time.Second)
	// what the dropped recovery sent arrives late, ahead of the replacement's own
	f.processed(1, live, f.now(), r.requestID)
	f.runWithAlives(time.Minute)
	expect(t, f.inFlight(live), second.requestID, "the replacement in flight after the dropped recovery's message")
	expect(t, f.m.byID[live].failures, 0, "failures in a row of the live producer")
}
