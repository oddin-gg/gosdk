package recovery

import (
	"testing"
	"time"
)

// A producer that is down and is disabled at the moment its recovery completes is not
// brought up by it: the status of a disabled producer is left alone. Nothing is missing
// once the client enables it again, so the tick brings it up.

// livePutDownByAResetOfTheNetAndDisabledBeforeItsFollowUpCompletes is a reset of the
// safety net done while the live producer is disabled, the live producer enabled
// again after it and down for it, and disabled again with its follow-up recovery in
// flight, which then completes.
func livePutDownByAResetOfTheNetAndDisabledBeforeItsFollowUpCompletes(t *testing.T) *netFeed {
	t.Helper()
	f := upNet(t, all)
	f.cat.disabled[live] = true
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	f.resetDone()
	f.complete(f.lastSnapshot(pre), 1)
	delete(f.cat.disabled, live)
	f.alive(live)
	f.expectCause(live, causeSafetyNetReset, "the live producer put down for the reset it was disabled through")
	expectDown(t, f.feed, live, true, "the live producer with its follow-up in flight")
	if f.inFlight(live) == 0 {
		t.Fatal("no follow-up recovery of the live producer in flight")
	}
	f.cat.disabled[live] = true
	f.complete(f.lastSnapshot(live), 1)
	expect(t, f.inFlight(live), 0, "the live recovery in flight once complete")
	return f
}

func TestUpAfterDisabled_LiveDisabledBeforeItsFollowUpAfterAResetCompletesIsUpOnceEnabled(t *testing.T) {
	f := livePutDownByAResetOfTheNetAndDisabledBeforeItsFollowUpCompletes(t)
	f.advance(time.Second)
	expectDown(t, f.feed, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f.feed, live, false, "the live producer enabled again with nothing missing")
}

func TestUpAfterDisabled_ProducerDownForALostChannelAndDisabledUntilItsRecoveryCompletesIsUpOnceEnabled(t *testing.T) {
	f := upWith(t, all)
	f.m.channelLost(sid(1))
	expectDown(t, f, live, true, "the live producer with its channel lost")
	f.m.channelReopened(sid(1))
	f.alive(live)
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery of the live producer in flight")
	}
	f.cat.disabled[live] = true
	f.complete(f.lastSnapshot(live), 1)
	expect(t, f.inFlight(live), 0, "the live recovery in flight once complete")
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer, disabled, once its recovery completed")
	delete(f.cat.disabled, live)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled again with nothing missing")
}

func TestUpAfterDisabled_ProducerDownForALostConnectionAndDisabledUntilItsRecoveryCompletesIsUpOnceEnabled(t *testing.T) {
	f := upWith(t, all)
	f.m.connectionDown()
	expectDown(t, f, live, true, "the live producer with the connection lost")
	f.m.connectionUp()
	f.alive(live)
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery of the live producer in flight")
	}
	f.cat.disabled[live] = true
	f.complete(f.lastSnapshot(live), 1)
	expect(t, f.inFlight(live), 0, "the live recovery in flight once complete")
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer, disabled, once its recovery completed")
	delete(f.cat.disabled, live)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled again with nothing missing")
}

// ---- what keeps an enabled producer down at the tick

func TestUpAfterDisabled_ProducerWithAGapOpenStaysDown(t *testing.T) {
	f := upWith(t, all)
	f.m.channelLost(sid(1)) // the channel is not reopened: nothing can be asked for
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, true, "the live producer with its gap open")
	expectCalls(t, f, live, 1, "recoveries asked for")
}

func TestUpAfterDisabled_ProducerWithItsRecoveryInFlightStaysDown(t *testing.T) {
	f := upWith(t, all)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	f.accept(f.lastSnapshot(live))
	f.advance(time.Second)
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery in flight")
	}
	expectDown(t, f, live, true, "the live producer with its recovery in flight")
}

// The live producer is disabled through the net's recoveries and enabled while the reset
// is under way: it has a gap and no recovery, and is down for the reset until it is done.
func TestUpAfterDisabled_ProducerEnabledWhileAResetIsUnderWayStaysDownUntilItIsDone(t *testing.T) {
	f := upNet(t, all)
	f.cat.disabled[live] = true
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	expectSessions(t, f.resetSessions(), []int{1}, "resets asked")
	delete(f.cat.disabled, live)
	f.alive(live)
	f.expectCause(live, causeSafetyNetReset, "the live producer enabled while the reset is under way")
	told := len(f.statusesOf(live))
	f.advance(time.Second)
	f.advance(time.Second)
	expectDown(t, f.feed, live, true, "the live producer while the reset is under way")
	expect(t, len(f.statusesOf(live)), told, "status changes of the live producer while the reset is under way")
	expect(t, f.m.hasGaps(f.m.byID[live]), true, "a gap of the reset open")
	expect(t, f.inFlight(live), 0, "its recovery in flight")
}

func TestUpAfterDisabled_ProducerNeverRecoveredStaysDown(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	p := f.m.byID[live]
	// its recovery is in flight and given up with nothing seen: no gap, none in flight
	f.m.giveUp(p, f.m.mono(), "test", true)
	p.active, p.gap = nil, nil
	for _, s := range f.m.sessions {
		s.lane(live).gap = nil
	}
	if p.everRecovered || !p.down {
		t.Fatal("the producer is not down and never recovered")
	}
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer that never recovered")
}

func TestUpAfterDisabled_DisabledProducerStaysDownUntilEnabled(t *testing.T) {
	f := livePutDownByAResetOfTheNetAndDisabledBeforeItsFollowUpCompletes(t)
	told := len(f.statusesOf(live))
	f.runWithAlives(time.Minute)
	expectDown(t, f.feed, live, true, "the live producer while it is disabled")
	expect(t, len(f.statusesOf(live)), told, "status changes of the disabled producer")
}

func TestUpAfterDisabled_ProducerStaysDownWhileTheFeedCloses(t *testing.T) {
	f := upWith(t, all)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	f.cat.disabled[live] = true
	f.complete(f.lastSnapshot(live), 1)
	delete(f.cat.disabled, live)
	f.m.beginClosing()
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer while the feed closes")
}

func TestUpAfterDisabled_ProducerDownForTheProcessingDelayIsLeftToTheDelayCheck(t *testing.T) {
	f := upWith(t, all)
	f.alive(live)
	f.live(1, live, 25*time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, f.lastStatus(live).cause, causeProcessingDelay, "the cause")
	told := len(f.statusesOf(live))
	f.advance(time.Second)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer while a session processes it late")
	expect(t, len(f.statusesOf(live)), told, "status changes while the delay lasts")
}

func TestUpAfterDisabled_ProducerUpIsToldOnceNoMatterHowLongTheTicksGoOn(t *testing.T) {
	f := upWith(t, all)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	f.cat.disabled[live] = true
	f.complete(f.lastSnapshot(live), 1)
	delete(f.cat.disabled, live)
	told := len(f.statusesOf(live))
	f.runWithAlives(5 * time.Minute)
	expect(t, len(f.statusesOf(live)), told+1, "status changes after it is enabled")
	expectDown(t, f, live, false, "the live producer")
	expect(t, f.lastStatus(live).cause, causeRecoveryCompleted, "the cause it comes up with")
}

// ---- the reset's gap on a disabled producer's lane

// The live producer is disabled through a reset, which leaves its lane's gap open. A
// second reset that is refused, or cancelled, leaves that gap and its flag alone: live,
// enabled after it, is down for the reset until its recovery has completed.
func liveDisabledThroughAResetAndASecondOne(t *testing.T, second func(f *netFeed)) {
	t.Helper()
	f := upNet(t, all)
	f.cat.disabled[live] = true
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	f.resetDone()
	f.complete(f.lastSnapshot(pre), 1)
	before = f.calls()
	if f.stale(1, oldAge, 20*time.Minute, f.untilAsked(before)) < 0 {
		t.Fatal("the net did not ask for a second reset")
	}
	second(f)
	delete(f.cat.disabled, live)
	told := len(f.statusesOf(live))
	f.alive(live)
	expectDown(t, f.feed, live, true, "the live producer enabled after the second reset")
	f.expectCause(live, causeSafetyNetReset, "its cause")
	for range 3 {
		f.advance(time.Second)
	}
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("the live producer was reported up (%s) before its recovery completed", c.cause)
		}
	}
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f.feed, live, false, "the live producer once its recovery completed")
}

func TestUpAfterDisabled_RefusedSecondResetLeavesTheFlagOfTheFirstOnADisabledProducersGap(t *testing.T) {
	liveDisabledThroughAResetAndASecondOne(t, func(f *netFeed) {
		f.accept(f.lastSnapshot(pre))
		f.resetRefused()
	})
}

func TestUpAfterDisabled_CancelledSecondResetLeavesTheFlagOfTheFirstOnADisabledProducersGap(t *testing.T) {
	liveDisabledThroughAResetAndASecondOne(t, func(f *netFeed) {
		f.refuse(f.lastSnapshot(pre))
	})
}

// A reset that is done and a producer enabled after it, whose request is held back (no
// alive of it yet): the tick alone puts it down for the reset, with no request.
func TestUpAfterDisabled_TickPutsAProducerEnabledAfterAFinishedResetDownWhileItsRequestIsHeldBack(t *testing.T) {
	f := upNet(t, all)
	f.cat.disabled[live] = true
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	f.resetDone()
	f.complete(f.lastSnapshot(pre), 1)
	expectDown(t, f.feed, live, false, "the disabled live producer, untouched by the reset")
	delete(f.cat.disabled, live)
	// held back: its last alive is recent, the one after its last request was given up is not in
	held := f.m.byID[live]
	held.hasAlive, held.inactive, held.lastAliveAt, held.awaitsAlive = true, false, f.m.mono(), true
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	expectDown(t, f.feed, live, true, "the live producer enabled after the reset, at the tick")
	f.expectCause(live, causeSafetyNetReset, "its cause")
	expect(t, len(f.snapshots(live)), asked, "recoveries asked for the live producer while held back")
}

// A pending reset that a session's own snapshot_complete of an asked producer cancels
// is cancelled with the backoff and no counter or warning, a disabled producer among
// those asked or not: the evidence is that the session has what the recovery sent. The
// tick finds nothing left to report.
func TestUpAfterDisabled_PendingResetCancelledByTheSessionsOwnSnapshotCompleteIsSilentEvenWithADisabledAskedProducer(t *testing.T) {
	f := upNet(t, all)
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	f.cat.disabled[live] = true
	f.snapshotComplete(1, pre, f.lastSnapshot(pre).requestID)
	f.advance(time.Second)
	expect(t, f.m.session(sid(1)).pending == nil, true, "the pending reset is cancelled")
	expect(t, len(f.out.resets), 0, "resets asked for")
	expect(t, f.m.counters.resetRequestsFailed, 0, "resets counted as not made")
	expect(t, f.logCount("disabled after the net asked"), 0, "warnings naming the disabled producer")
}
