package recovery

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A producer that is down and is disabled at the moment its recovery completes is not
// brought up by it: the status of a disabled producer is left alone. Once the client enables
// it again, the recovery of its disabled period brings it up when it completes.
// A recovery that the session dropped because the producer was disabled keeps its gaps and is
// no such completion; what remains are completions the machine handles after the client
// disabled the producer (the session let them through while it was enabled), and the ends of
// a gap that bring a disabled producer up (a session closed, a request refused).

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

func TestUpAfterDisabled_LiveDisabledBeforeItsFollowUpAfterAResetCompletesIsUpOnceRecovered(t *testing.T) {
	f := livePutDownByAResetOfTheNetAndDisabledBeforeItsFollowUpCompletes(t)
	f.advance(time.Second)
	expectDown(t, f.feed, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f.feed, live, false, "the live producer enabled again with its disabled period recovered")
}

func TestUpAfterDisabled_ProducerDownForALostChannelAndDisabledUntilItsRecoveryCompletesIsUpOnceRecovered(t *testing.T) {
	f := upWith(t, all)
	f.lost(1)
	expectDown(t, f, live, true, "the live producer with its channel lost")
	f.reopened(1)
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
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled again with its disabled period recovered")
}

func TestUpAfterDisabled_ProducerDownForALostConnectionAndDisabledUntilItsRecoveryCompletesIsUpOnceRecovered(t *testing.T) {
	f := upWith(t, all)
	f.connectionDown()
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
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled again with its disabled period recovered")
}

// ---- what keeps an enabled producer down at the tick

func TestUpAfterDisabled_ProducerWithAGapOpenStaysDown(t *testing.T) {
	f := upWith(t, all)
	f.lost(1) // the channel is not reopened: nothing can be asked for
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, true, "the live producer with its gap open")
	expectCalls(t, f, live, 1, "recoveries asked for")
}

// Two sessions; the first lost its channel and has the only gap; its recovery is in flight, and
// the session closes: no gap remains while the recovery is still active. The producer stays down
// until the session that is left has completed it.
func TestUpAfterDisabled_ProducerWithItsRecoveryInFlightAndNoGapStaysDown(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	if f.inFlight(live) != r.requestID {
		t.Fatal("the live recovery is not in flight")
	}
	f.close(1)
	expect(t, f.inFlight(live), r.requestID, "the live recovery in flight once the session is gone")
	expect(t, f.m.hasDownGaps(f.m.byID[live]), false, "gaps that keep it down")
	f.advance(time.Second)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer while its recovery is in flight")
	f.complete(r, 2)
	expectDown(t, f, live, false, "the live producer once the session that is left completed it")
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
	f.lost(1)
	f.reopened(1)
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
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	f.cat.disabled[live] = true
	f.complete(f.lastSnapshot(live), 1)
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	told := len(f.statusesOf(live))
	f.runWithAlives(5 * time.Minute)
	expect(t, len(f.statusesOf(live)), told, "status changes after its disabled period is recovered")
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

// ---- how a pending reset's cancellation is reported

// netWithResetPending is session 1, with the net's recoveries asked for, the prematch one
// accepted, the live one not (it is the one a refusal ends).
func netWithResetPending(t *testing.T) *netFeed {
	t.Helper()
	f := upNet(t, all)
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	if f.m.session(sid(1)).pending == nil {
		t.Fatal("no reset pending")
	}
	return f
}

// expectNotMade checks the pending reset is cancelled and counted as not made failed times,
// with that many cancellation warnings in all; disabled is the producer the one warning of a
// cancellation for a disabled producer must name, 0 for none.
func (n *netFeed) expectNotMade(failed, disabled int, what string) {
	n.t.Helper()
	expect(n.t, n.m.session(sid(1)).pending == nil, true, what+": the pending reset is cancelled")
	expect(n.t, len(n.out.resets), 0, what+": resets asked for")
	expect(n.t, n.m.counters.resetRequestsFailed, failed, what+": resets counted as not made")
	expect(n.t, n.logCount("The safety net did not reset session"), failed, what+": cancellation warnings in all")
	named := 0
	if disabled != 0 {
		named = 1
	}
	expect(n.t, n.logCount(fmt.Sprintf("producer %d was disabled after the net asked for its recovery", disabled)), named,
		what+": warnings naming the disabled producer")
	if disabled == 0 {
		expect(n.t, n.logCount("was disabled after the net asked for its recovery"), 0, what+": warnings naming a disabled producer")
	}
}

// The session's own snapshot_complete of an asked recovery cancels the reset with the net's
// backoff and no count: the session has what the recovery sent. With a producer the net
// asked for disabled, that is what the reset is not made for, and it is reported.
func TestReportedCancel_SnapshotCompleteWithADisabledAskedProducerIsCountedAndWarned(t *testing.T) {
	f := netWithResetPending(t)
	f.cat.disabled[live] = true
	f.snapshotComplete(1, pre, f.lastSnapshot(pre).requestID)
	f.expectNotMade(1, live, "snapshot_complete with live disabled")
	f.advance(time.Second)
	f.expectNotMade(1, live, "the tick after it, which reports nothing more")
}

func TestReportedCancel_SnapshotCompleteWithNoDisabledProducerIsSilent(t *testing.T) {
	f := netWithResetPending(t)
	f.snapshotComplete(1, pre, f.lastSnapshot(pre).requestID)
	f.expectNotMade(0, 0, "snapshot_complete")
	expect(t, f.m.session(sid(1)).nextResetAt > f.m.mono(), true, "the net's backoff started")
	expect(t, f.logCount("did not reset session"), 0, "warnings")
}

// A recovery that ends, refused or given up, cancels the reset that asked for it: a refusal is
// counted and warned with its own reason, a recovery given up is not; a producer the net asked
// for that is disabled meanwhile is reported instead, in both.
func TestReportedCancel_RefusalWithADisabledAskedProducerNamesTheProducer(t *testing.T) {
	f := netWithResetPending(t)
	f.cat.disabled[pre] = true
	f.refuse(f.lastSnapshot(live))
	f.expectNotMade(1, pre, "refusal with prematch disabled")
}

func TestReportedCancel_RefusalWithNoDisabledProducerIsCountedWithItsOwnReason(t *testing.T) {
	f := netWithResetPending(t)
	f.refuse(f.lastSnapshot(live))
	f.expectNotMade(1, 0, "refusal")
	expect(t, f.logCount("ended before it: refused by the API"), 1, "warnings of the refusal")
}

func TestReportedCancel_GivenUpRecoveryWithADisabledAskedProducerIsCountedAndWarned(t *testing.T) {
	f := netWithResetPending(t)
	f.cat.disabled[live] = true
	f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
	f.expectNotMade(1, live, "given up with live disabled")
}

func TestReportedCancel_GivenUpRecoveryWithNoDisabledProducerIsSilent(t *testing.T) {
	f := netWithResetPending(t)
	f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
	f.expectNotMade(0, 0, "given up")
	expect(t, f.logCount("did not reset session"), 0, "warnings")
}

// The net's asked recovery times out: the reset is not made, counted once with the timeout as
// the reason, and the net waits (its backoff). With a producer the net asked for disabled, that
// producer is the reason reported instead, once.
func TestReportedCancel_TimeoutWithNoDisabledProducerIsCountedWithItsOwnReason(t *testing.T) {
	f := netWithResetPending(t)
	before := f.m.counters.timedOut
	f.runWithAlives(6 * time.Minute)
	expect(t, f.m.counters.timedOut > before, true, "a recovery timed out")
	f.expectNotMade(1, 0, "timeout")
	expect(t, f.logCount("ended before it: timed out"), 1, "warnings of the timeout")
	expect(t, f.m.session(sid(1)).nextResetAt > f.m.mono(), true, "the net's backoff started")
}

func TestReportedCancel_TimeoutWithADisabledAskedProducerNamesTheProducer(t *testing.T) {
	f := netWithResetPending(t)
	a := f.m.byID[live].active
	f.cat.disabled[live] = true
	f.m.failed(f.m.byID[live], a, f.m.mono(), "no snapshot complete", endedTimedOut)
	f.expectNotMade(1, live, "timeout with live disabled")
	expect(t, f.logCount("ended before it: timed out"), 0, "warnings of the timeout")
	expect(t, f.m.session(sid(1)).nextResetAt > f.m.mono(), true, "the net's backoff started")
}

// Each check of the last acceptance that cancels the reset reports a producer the net asked for
// that is disabled instead of its own reason, once; with every producer enabled it reports its
// own. (The check for another session's missing queue is behind the one for a producer that
// cannot be asked, which includes it, and no sequence reaches it.)
func TestReportedCancel_LastAcceptanceChecksNameADisabledAskedProducer(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		setup  func(f *netFeed)
	}{
		{"changed producer", "has no accepted recovery of the net's", func(f *netFeed) {
			f.m.byID[pre].active = nil
		}},
		{"cannot be asked", "could not be asked for again after the reset", func(f *netFeed) {
			f.m.byID[pre].retryAt = f.m.mono() + time.Hour
		}},
		{"offset lapsed", "has lapsed since the net asked", func(f *netFeed) {
			tr := f.m.byID[pre]
			tr.aliveInterval = time.Second
			tr.lastAliveAt = f.m.mono() - 10*time.Second
		}},
		{"open gap", "has a gap open that its recovery", func(f *netFeed) {
			f.m.byID[pre].gap = f.m.openGap(nil, f.now().Add(-time.Minute), false, causeStarting)
		}},
		{"checkpoint ahead", "lies after the producer's clock", func(f *netFeed) {
			f.m.session(sid(1)).lane(pre).checkpoint = f.now().Add(time.Hour)
		}},
		{"outside the window", "reaches back past the producer's recovery window", func(f *netFeed) {
			f.m.session(sid(1)).lane(pre).checkpoint = f.now().Add(-4 * 24 * time.Hour)
		}},
		{"window edge", "starts so near the edge", func(f *netFeed) {
			// a recovery that started before the session's checkpoint, as a client's rewind does
			a := f.m.session(sid(1)).pending.asked[pre]
			a.after = f.now().Add(-3 * 24 * time.Hour)
			a.netAfter = a.after
			a.earlier = map[uuid.UUID]string{sid(1): "a client's rewind"}
		}},
	}
	for _, c := range cases {
		for _, disabled := range []bool{false, true} {
			t.Run(c.name+map[bool]string{false: ", all enabled", true: ", live disabled"}[disabled], func(t *testing.T) {
				f := netWithResetPending(t)
				c.setup(f)
				if disabled {
					f.cat.disabled[live] = true
				}
				f.lastAcceptanceNow()
				if disabled {
					f.expectNotMade(1, live, c.name)
					expect(t, f.logCount(c.reason), 0, c.name+": warnings of its own reason")
				} else {
					f.expectNotMade(1, 0, c.name)
					expect(t, f.logCount(c.reason), 1, c.name+": warnings of its own reason")
				}
			})
		}
	}
}

// ---- a gap that opened while the producer was disabled, found at the tick

// liveDownForTheDelayWithItsChannelLostWhileDisabled is the live producer, down for a
// processing delay, disabled while its session's channel is lost and bound again, and enabled
// once its session is on time: the lane has a gap that no recovery of the producer covers, and
// no delay is left to keep it down.
func liveDownForTheDelayWithItsChannelLostWhileDisabled(t *testing.T) *feed {
	t.Helper()
	f := upWith(t, all)
	f.alive(live)
	f.live(1, live, 25*time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, f.lastStatus(live).cause, causeProcessingDelay, "the cause")
	f.cat.disabled[live] = true
	f.lost(1)
	delete(f.cat.disabled, live)
	f.live(1, live, 0)
	return f
}

// A producer down for a processing delay is not brought up when the delay is over while a gap
// is open: it is down for the disabled period, which the lost channel's gap joined, until a
// recovery has reached the session.
func TestUpAfterDisabled_ProducerDownForTheDelayStaysDownWhileAGapIsOpenOnceTheDelayIsOver(t *testing.T) {
	f := liveDownForTheDelayWithItsChannelLostWhileDisabled(t)
	told := len(f.statusesOf(live))
	f.advance(time.Second)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer with a gap open and no delay")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "the cause")
	for _, st := range f.statusesOf(live)[told:] {
		if !st.down {
			t.Fatalf("the producer was told up with a gap open: %+v", st)
		}
	}
	f.reopened(1)
	f.alive(live)
	expectDown(t, f, live, true, "the live producer while its recovery is in flight")
	f.complete(f.lastSnapshot(live), 1)
	expectDown(t, f, live, false, "the live producer once the recovery reached the session")
}

// What the tick puts an enabled producer down for is the disabled period, whose gap a channel
// or the connection lost while the producer was disabled joined, or the producer's own gap when
// it fell silent, never a recovery that was dropped.
func TestUpAfterDisabled_TickPutsAProducerDownForTheDisabledPeriodOrItsOwnGap(t *testing.T) {
	cases := map[string]struct {
		open func(f *feed)
		want statusCause
	}{
		"channel": {func(f *feed) { f.lost(1) }, causeEnabledAgain},
		"connection": {func(f *feed) {
			f.connectionDown()
			f.m.connectionUp()
		}, causeEnabledAgain},
		"silence": {func(f *feed) {
			f.m.openProducerGap(f.m.byID[live], f.now(), causeAliveIntervalViolation)
		}, causeAliveIntervalViolation},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := upWith(t, all)
			f.cat.disabled[live] = true
			c.open(f)
			expectDown(t, f, live, false, "the disabled live producer, left alone")
			delete(f.cat.disabled, live)
			f.advance(time.Second)
			expectDown(t, f, live, true, "the live producer once enabled")
			expect(t, f.lastStatus(live).cause, c.want, "the cause")
		})
	}
}
