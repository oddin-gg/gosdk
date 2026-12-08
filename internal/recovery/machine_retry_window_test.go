package recovery

import (
	"fmt"
	"testing"
	"time"
)

// A session drops, while the client has the producer disabled, a recovery that covered the
// producer's gap older than a window of an hour, and was asked for from the window's start plus
// the edge margin. The recovery that asks again ten seconds later asks from where the dropped
// one asked, still inside the window, not from the edge as it is then: what the dropped one
// sent in those seconds is asked for again. The client still resumes from the start of the
// producer's gap.
func TestDiscard_RecoveryClampedToTheWindowIsAskedAgainFromWhereItAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	outage := f.m.byID[live].gap.from
	first := f.lastSnapshot(live)
	expect(t, first.after.After(outage), true, "the first recovery is clamped to the window")
	f.accept(first)
	f.runWithAlives(10 * time.Second)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, first.requestID)
	f.snapshotComplete(1, live, first.requestID)
	delete(f.cat.disabled, live)
	f.runWithAlives(10 * time.Second)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the dropped recovery asked, not from the edge as it is then")
	got, _ := f.resume(live)
	expectTime(t, got, outage, "the client resumes from the start of the producer's gap")
}

// Once the start the dropped recovery asked from has left the window, the recovery that asks
// again is clamped to the window as any: from the edge.
func TestDiscard_RecoveryAskedAgainOnceItsStartLeftTheWindowIsClamped(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	first := f.lastSnapshot(live)
	f.accept(first)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, first.requestID)
	f.snapshotComplete(1, live, first.requestID)
	f.runWithAlives(2 * time.Minute)
	delete(f.cat.disabled, live)
	f.runWithAlives(10 * time.Second)
	again := f.lastSnapshot(live)
	low := f.m.byID[live].earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, again.after.Before(low), false, "inside the window")
	expectTime(t, again.after, low.Add(edgeMargin(f.m.byID[live])), "from the edge")
}

// clampedFeed is a window of an hour and these sessions: the live producer's gap is older
// than the window, so its first recovery, returned, is clamped to the window's start plus the
// edge margin.
func clampedFeed(t *testing.T, sessions ...int) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	for _, n := range sessions {
		f.open(n, all)
	}
	f.startFeed()
	f.bothUp(sessions...)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	first := f.lastSnapshot(live)
	expect(t, first.after.After(f.m.byID[live].gap.from), true, "the first recovery is clamped to the window")
	return f, first
}

// aliveChannelOnly moves the clock second by second, ticking each time, with alives of both
// producers on the alive channel every ten seconds: the sessions take the prematch producer's
// alives and nothing of the live one, which the alive channel says sends.
func aliveChannelOnly(f *feed, total time.Duration, sessions ...int) {
	for range int(total / time.Second) {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
			for _, n := range sessions {
				f.sessionAlive(n, pre)
			}
		}
		f.m.tick()
	}
}

// clampedTwice has the clamped recovery fail on the snapshot-complete timeout, accepted and
// never heard of, and its re-issue, clamped to the edge as it is minutes later, accepted:
// the sessions' queues may hold what each sent. It runs on until the first one's start has
// left the window and the second one's has not, and returns both.
func clampedTwice(t *testing.T, f *feed, older snapshotRequest) snapshotRequest {
	t.Helper()
	f.accept(older)
	for i := 0; i < 400 && f.lastSnapshot(live).requestID == older.requestID; i++ {
		f.runWithAlives(time.Second)
	}
	newer := f.lastSnapshot(live)
	expect(t, newer.requestID != older.requestID, true, "the re-issue")
	expect(t, newer.after.After(older.after.Add(5*time.Minute)), true, "the newer start, minutes after the older")
	f.accept(newer)
	f.runWithAlives(20 * time.Second)
	low := f.m.byID[live].earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, older.after.Before(low), true, "the older start has left the window")
	expect(t, newer.after.Before(low), false, "the newer start is inside the window")
	return newer
}

// The session drops what it still holds of two recoveries, the older one ended without
// reaching it and the newer one in flight, while the client has the producer disabled. The
// older start has left the window, the newer one has not: the recovery that asks again asks
// from the newer one's start, not from the edge as it is then, which lies past it.
func TestDiscard_TwoRecoveriesDroppedAreAskedAgainFromTheEarliestStartStillInsideTheWindow(t *testing.T) {
	f, older := clampedFeed(t, 1)
	newer := clampedTwice(t, f, older)
	f.cat.disabled[live] = true
	f.advance(time.Second)
	f.m.recoveryDiscarded(sid(1), live, older.requestID)
	f.m.recoveryDiscarded(sid(1), live, newer.requestID)
	aliveChannelOnly(f, 10*time.Second, 1)
	delete(f.cat.disabled, live)
	f.runWithAlives(10 * time.Second)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != newer.requestID, true, "asked for again")
	expectTime(t, again.after, newer.after, "from the newer recovery's start, the earliest still inside the window")
}

// Two sessions each drop a different one of the two recoveries while the client has the
// producer disabled: the first the older, which ended without reaching it, the second the
// newer, in flight. Once the producer is enabled, the first takes the newer one's marker,
// and it completes. The recovery that asks again asks from the earliest start still inside
// the window among both lanes' gaps, the newer one's: the older one's, earlier but outside
// the window, hides it on neither lane.
func TestDiscard_TwoLanesThatDroppedDifferentRecoveriesAskAgainFromTheEarliestStartStillInsideTheWindow(t *testing.T) {
	f, older := clampedFeed(t, 1, 2)
	newer := clampedTwice(t, f, older)
	f.cat.disabled[live] = true
	f.advance(time.Second)
	f.m.recoveryDiscarded(sid(1), live, older.requestID)
	f.m.recoveryDiscarded(sid(2), live, newer.requestID)
	aliveChannelOnly(f, 10*time.Second, 1, 2)
	delete(f.cat.disabled, live)
	f.runWithAlives(10 * time.Second)
	expect(t, f.lastSnapshot(live).requestID, newer.requestID, "the newer recovery is still in flight")
	f.snapshotComplete(1, live, newer.requestID)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != newer.requestID, true, "asked for again")
	expectTime(t, again.after, newer.after, "from the newer recovery's start, the earliest of both lanes still inside the window")
}

// clampedThenQuiet has the clamped recovery complete on the session's marker, and the session
// then take nothing of the live producer for half a minute while the alive channel says it
// sends: the lane is quiet, so late from the checkpoint of its last take, which was before the
// completion, and so before the clamped recovery's start. A queue length limit may have dropped
// what the queue held meanwhile, the replay ahead of the marker with it.
func clampedThenQuiet(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f, clamped := clampedFeed(t, 1)
	f.complete(clamped, 1)
	expect(t, f.inFlight(live), 0, "the clamped recovery completed")
	aliveChannelOnly(f, 30*time.Second, 1)
	l := laneOf(f, 1, live)
	expect(t, l.lateSet, true, "the session is late")
	expect(t, l.lateFrom.Before(clamped.after), true, "late from before where the clamped recovery's messages began")
	return f, clamped
}

// The session is on time again: the delay recovery asks from where the clamped recovery asked,
// still inside the window, not from the edge as it is then, which would skip the first half
// minute of what the clamped one sent.
func TestDelay_ALaneLateOverAClampedRecoveryAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedThenQuiet(t)
	f.clock.advance(time.Millisecond)
	f.live(1, live, 0)
	expect(t, len(laneOf(f, 1, live).jumps), 0, "the completion's jump is forgotten")
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the delay recovery")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The session's queue is lost while it is still late: the loss's gap takes the late start, and
// the recovery of the loss asks from where the clamped recovery asked, not from the edge.
func TestMachine_AQueueLostWhileLateOverAClampedRecoveryAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedThenQuiet(t)
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The session takes a message of the clamped recovery's replay and its marker, and its queue
// is lost ten seconds after the completion, the lane having taken nothing of the producer
// since: not quiet for long enough to be late yet, its loss's gap starts at the checkpoint of
// its last take, before the completion (dropStart), where a queue length limit may have
// dropped what followed, the rest of the replay ahead of the marker with it. The recovery of
// the loss asks from where the clamped one asked, not from the edge ten seconds on.
func TestMachine_AQueueLostAfterAClampedRecoveryCompletedAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	f.processed(1, live, clamped.after, clamped.requestID)
	f.clock.advance(100 * time.Millisecond)
	f.snapshotComplete(1, live, clamped.requestID)
	expect(t, f.inFlight(live), 0, "the clamped recovery completed")
	aliveChannelOnly(f, 10*time.Second, 1)
	l := laneOf(f, 1, live)
	expect(t, l.lateSet, false, "the session is not late")
	f.lost(1)
	expect(t, l.gap.from.Before(clamped.after), true, "the loss's gap reaches back past the clamped recovery's start")
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The session's queue is lost while the clamped recovery is in flight, accepted, and the queue
// may hold part of what it sent: the recovery given up for the loss asks again, once the queue
// is back ten seconds later, from where the clamped one asked, not from the edge as it is then.
func TestMachine_AQueueLostWhileAClampedRecoveryIsInFlightAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	f.runWithAlives(10 * time.Second)
	f.lost(1)
	aliveChannelOnly(f, 10*time.Second)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// lateThroughAClampedRecovery has the session late, from a checkpoint the live producer's
// silence of seventy minutes then leaves outside the window, when the producer is back. The
// clamped recovery of its gap completes on the session's marker, after a message of its replay
// the session took: its backlog held that replay, which the queue's limit may have dropped in
// part. Ten seconds on, the lane has taken nothing since, and is not quiet yet.
func lateThroughAClampedRecovery(t *testing.T) (*feed, snapshotRequest, *lane) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.live(1, live, time.Minute)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, live)
	expect(t, l.lateSet, true, "the session is late")
	f.advance(70 * time.Minute)
	f.alive(live)
	clamped := f.lastSnapshot(live)
	expect(t, clamped.after.After(l.lateFrom), true, "the recovery is clamped past the late start")
	f.accept(clamped)
	f.processed(1, live, clamped.after, clamped.requestID)
	f.clock.advance(100 * time.Millisecond)
	f.snapshotComplete(1, live, clamped.requestID)
	expect(t, f.inFlight(live), 0, "the clamped recovery completed")
	f.advance(10 * time.Second)
	return f, clamped, l
}

// The session's next take, on time, ends the lateness and forgets the completion's jump: the
// late start keeps where the clamped recovery asked, and the delay recovery asks from there,
// not from the edge as it is then.
func TestDelay_ALaneLateWhileAClampedRecoveryCompletesAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped, l := lateThroughAClampedRecovery(t)
	f.live(1, live, 0)
	expect(t, len(l.jumps), 0, "the completion's jump is forgotten")
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the delay recovery")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The session's next take is late still: it ends no lateness, and forgets the completion's
// jump all the same. The session's queue is then lost: the loss's gap takes the late start
// with where the clamped recovery asked, and the recovery of the loss asks from there, not
// from the edge.
func TestMachine_AQueueLostWhileStillLateAfterAClampedRecoveryCompletedAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped, l := lateThroughAClampedRecovery(t)
	f.live(1, live, time.Minute)
	expect(t, len(l.jumps), 0, "the completion's jump is forgotten")
	expect(t, l.lateSet, true, "the session is late still")
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The clamped recovery, accepted, times out with nothing of it heard, and the session's queue,
// which may still hold what it sent, is lost before the re-issue: the recovery of the loss
// asks from where the timed-out one asked, still inside the window, not from the edge as it
// is then.
func TestMachine_AQueueLostAfterAClampedRecoveryTimedOutAsksAgainFromWhereItAsked(t *testing.T) {
	settings := defaultSettings()
	settings.snapshotCompleteTimeout = 30 * time.Second
	f := newFeedWith(t, settings, 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	// the session takes the alive too: it is not quiet, and on time
	f.sessionAlive(1, live)
	clamped := f.lastSnapshot(live)
	expect(t, clamped.after.After(f.m.byID[live].gap.from), true, "the recovery is clamped to the window")
	f.accept(clamped)
	for i := 0; i < 60 && f.inFlight(live) > 0; i++ {
		f.runWithAlives(time.Second)
	}
	expect(t, f.inFlight(live), 0, "the clamped recovery timed out")
	expect(t, len(f.snapshots(live)), 2, "not asked for again yet")
	l := laneOf(f, 1, live)
	expect(t, l.lateSet || l.gap != nil, false, "the session has no start of its own before the loss")
	f.lost(1)
	f.runWithAlives(10 * time.Second)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	low := f.m.byID[live].earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, clamped.after.Before(low), false, "the timed-out recovery's start is inside the window")
	expectTime(t, again.after, clamped.after, "from where the timed-out recovery asked")
}

// A snapshot-complete timeout of 20 seconds: the clamped recovery times out, and its re-issue,
// which asks from where it asked, is accepted, both starts inside the window. While the client
// has the producer disabled, the first session drops the newer one and the second the older one;
// once the producer is enabled, the second takes the newer one's marker, and it completes. The
// recovery that asks again asks from the older start, the earliest still inside the window among
// all the lanes' gaps, though the gap of the lane looked at first holds only the newer one.
func TestDiscard_TheEarliestStartInsideTheWindowIsTakenFromWhicheverLanesGapHoldsIt(t *testing.T) {
	settings := defaultSettings()
	settings.snapshotCompleteTimeout = 20 * time.Second
	f := newFeedWith(t, settings, 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	// the sessions take the alive too: neither is quiet, and neither is late
	f.sessionAlive(1, live)
	f.sessionAlive(2, live)
	older := f.lastSnapshot(live)
	expect(t, older.after.After(f.m.byID[live].gap.from), true, "the first recovery is clamped to the window")
	f.accept(older)
	for i := 0; i < 60 && f.lastSnapshot(live).requestID == older.requestID; i++ {
		f.runWithAlives(time.Second)
	}
	newer := f.lastSnapshot(live)
	expect(t, newer.requestID != older.requestID, true, "the re-issue")
	expectTime(t, newer.after, older.after, "the re-issue of the timed-out recovery asks from where it asked")
	f.accept(newer)
	f.cat.disabled[live] = true
	f.advance(time.Second)
	f.m.recoveryDiscarded(sid(1), live, newer.requestID)
	f.m.recoveryDiscarded(sid(2), live, older.requestID)
	aliveChannelOnly(f, 5*time.Second, 1, 2)
	delete(f.cat.disabled, live)
	f.runWithAlives(5 * time.Second)
	f.snapshotComplete(2, live, newer.requestID)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != newer.requestID, true, "asked for again")
	low := f.m.byID[live].earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, older.after.Before(low), false, "the older start is inside the window")
	expectTime(t, again.after, older.after, "from the older recovery's start, held by the second lane's gap")
}

// A producer's clock steadily an hour ahead of the SDK's, a window of an hour, and a client's
// start 90 minutes back: the recovery asks from the margin after the window's start, a minute
// after the SDK's clock, as for any producer ahead by about its window. A session drops it
// while the client has the producer disabled, and the recovery that asks again 20 seconds
// later asks from where the dropped one asked, still inside the window, not from the margin
// after the window's start as it is then, 20 seconds past it.
func TestDiscard_RecoveryOfAProducerAheadByItsWindowIsAskedAgainFromWhereItAsked(t *testing.T) {
	const ahead = time.Hour
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.from[pre] = f.now().Add(-90 * time.Minute)
	f.open(1, all)
	f.startFeed()
	f.aliveOffBy(pre, ahead, true)
	first := f.lastSnapshot(pre)
	expectTime(t, first.after, f.now().Add(ahead-time.Hour+windowEdgeMargin), "the first recovery's start, the margin after the window's start")
	expect(t, first.after.After(f.now()), true, "the first recovery starts after the SDK's clock")
	f.accept(first)
	aheadFor := func(d time.Duration) {
		for range int(d / time.Second) {
			f.clock.advance(time.Second)
			f.aliveOffBy(pre, ahead, true)
			f.m.tick()
		}
	}
	aheadFor(10 * time.Second)
	f.cat.disabled[pre] = true
	f.m.recoveryDiscarded(sid(1), pre, first.requestID)
	f.snapshotComplete(1, pre, first.requestID)
	delete(f.cat.disabled, pre)
	aheadFor(10 * time.Second)
	again := f.lastSnapshot(pre)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	low := f.now().Add(ahead - time.Hour)
	expect(t, first.after.Before(low), false, "the dropped recovery's start is inside the window")
	expectTime(t, again.after, first.after, "from where the dropped recovery asked, not from the margin after the window's start as it is then")
}

// Two sessions, a window of an hour: session 2's channel is lost and stays lost for an hour,
// so its gap is older than the window when the channel is back; session 1's channel is lost 40
// seconds after it, a gap that began inside the window by 20 seconds when both are back. The
// recovery covers both gaps and asks from where session 1's began: the margin after the
// window's start, from where a gap older than the window is asked for, lies 40 seconds past
// it, which the API still holds and session 1 never had.
func TestMachine_AGapInsideTheWindowKeepsItsStartBesideAGapOlderThanTheWindow(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	bound := map[int]bool{1: true, 2: true}
	run := func(d time.Duration) {
		for range int(d / time.Second) {
			f.clock.advance(time.Second)
			if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
				for _, p := range []int{pre, live} {
					f.alive(p)
					for n, b := range bound {
						if b {
							f.sessionAlive(n, p)
						}
					}
				}
			}
			f.m.tick()
		}
	}
	run(10 * time.Second)
	f.lost(2)
	bound[2] = false
	older := f.m.session(sid(2)).lane(pre).gap.from
	expect(t, older.IsZero(), false, "session 2's gap has a start")
	run(40 * time.Second)
	f.lost(1)
	bound[1] = false
	inside := f.m.session(sid(1)).lane(pre).gap.from
	expect(t, inside.After(older.Add(30*time.Second)), true, "session 1's gap begins at least 30 seconds after session 2's")
	run(inside.Add(time.Hour - 20*time.Second).Sub(f.now()))
	before := len(f.snapshots(pre))
	f.reopened(1)
	f.reopened(2)
	expect(t, len(f.snapshots(pre)), before+1, "a recovery once both channels are bound")
	low := f.now().Add(-time.Hour)
	expect(t, older.Before(low), true, "session 2's gap began before the window")
	expect(t, inside.Before(low), false, "session 1's gap began inside the window")
	expect(t, inside.Before(low.Add(windowEdgeMargin)), true, "session 1's gap began inside the margin after the window's start")
	expectTime(t, f.lastSnapshot(pre).after, inside, "from where session 1's gap began")
}

// clampedAfterALoss has a session on time, but whose checkpoint of the live producer stays an
// hour and a half old (its queue delivers the producer's alives, which move no checkpoint), lose
// its queue: the recovery of the loss is clamped to the window, and completes on the session's
// marker. The lane then has taken nothing of the live producer yet, and is not quiet.
func clampedAfterALoss(t *testing.T) (*feed, snapshotRequest, *lane) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	for range 540 {
		f.advance(10 * time.Second)
		f.alive(pre)
		f.alive(live)
		f.sessionAlive(1, pre)
		f.m.sessionAlive(sid(1), f.gen(1), live, f.now(), f.now(), f.stamp(), false, false)
	}
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	clamped := f.lastSnapshot(live)
	l := laneOf(f, 1, live)
	expect(t, l.gap != nil && clamped.after.After(l.gap.from), true, "the recovery of the loss is clamped to the window")
	f.complete(clamped, 1)
	expect(t, f.inFlight(live), 0, "the clamped recovery completed")
	expect(t, len(l.jumps), 1, "the lane keeps the completion's jump")
	f.advance(10 * time.Second)
	expect(t, l.lateSet, false, "the lane is not late")
	return f, clamped, l
}

// The first thing the session takes of the live producer after the clamped completion is a
// message older than the maximum inactivity: the first evidence of its lateness. A queue length
// limit may have dropped what its queue held ahead of it, the replay of the clamped recovery
// with it, so the delay recovery after the session is on time again asks from where the
// clamped one asked, as when the lane is found quiet instead (see
// TestDelay_ALaneLateOverAClampedRecoveryAsksAgainFromWhereItAsked).
func TestDelay_FirstLateLiveAfterAClampedCompletionAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped, l := clampedAfterALoss(t)
	f.live(1, live, 25*time.Second)
	expect(t, l.lateSet, true, "the first late delivery sets the late start")
	f.clock.advance(time.Millisecond)
	f.live(1, live, 0)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the delay recovery")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// As above, the first late sample an alive that its queue delivered.
func TestDelay_FirstLateAliveAfterAClampedCompletionAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped, l := clampedAfterALoss(t)
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), live, at, at, f.stamp(), true, false)
	expect(t, l.lateSet, true, "the first late alive sets the late start")
	f.clock.advance(time.Millisecond)
	f.live(1, live, 0)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the delay recovery")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// As above, the first late sample an alive that was handed to the client and not settled: it is
// judged once the next delivery is reported, and that delivery forgets the completion's jump
// first.
func TestDelay_FirstLateHeldAliveAfterAClampedCompletionAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped, l := clampedAfterALoss(t)
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), live, at, at, f.stamp(), true, true)
	expect(t, l.lateSet, false, "the alive is held, not judged yet")
	f.clock.advance(time.Millisecond)
	f.live(1, live, 0)
	expect(t, l.lateSet, true, "the next delivery's report judges it")
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the delay recovery")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// onTimeLive has session n take an on-time live message of the producer every second for
// total, the producers' alives on the alive channel as they come: the lane is on time, so
// nothing but a loss opens its gap.
func onTimeLive(f *feed, total time.Duration, n int) {
	for range int(total / time.Second) {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
			f.sessionAlive(n, pre)
		}
		f.live(n, live, 0)
		f.m.tick()
	}
}

// The session's queue is lost while the clamped recovery is in flight, accepted, and the
// session is on time, so its lane has no gap of its own before the loss: the recovery given up
// for the loss asks again, once the queue is back ten seconds later, from where the clamped one
// asked, not from the edge as it is then.
func TestMachine_AQueueLostOnTimeWhileAClampedRecoveryIsInFlightAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	onTimeLive(f, 10*time.Second, 1)
	f.lost(1)
	aliveChannelOnly(f, 10*time.Second)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The connection is lost while the clamped recovery is in flight, accepted, and the session
// is on time: the recovery is given up before the lanes lose their queues, and asks again,
// once the connection is back ten seconds later, from where the clamped one asked, not from
// the edge as it is then.
func TestMachine_TheConnectionLostWhileAClampedRecoveryIsInFlightAsksAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	onTimeLive(f, 10*time.Second, 1)
	f.connectionDown()
	aliveChannelOnly(f, 10*time.Second)
	f.m.connectionUp()
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "the recovery of the loss")
	expectTime(t, again.after, clamped.after, "from where the clamped recovery asked")
}

// The clamped recovery of the producer's own gap is accepted, and ten seconds on the producer
// says unsubscribed: it lost the request, and the machine gives it up. The recovery asked for
// again asks from where the given-up one asked, not from the edge ten seconds on.
func TestMachine_AClampedRecoveryGivenUpAtAnUnsubscribedAliveIsAskedAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	f.advance(10 * time.Second)
	f.unsubscribed(live)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "asked for again")
	expectTime(t, again.after, clamped.after, "from where the given-up recovery asked")
}

// As above, the producer silent for the twenty-five seconds after the API took the request.
func TestMachine_AClampedRecoveryGivenUpAtSilenceIsAskedAgainFromWhereItAsked(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "asked for again")
	expectTime(t, again.after, clamped.after, "from where the given-up recovery asked")
}

// The producer says unsubscribed one second after the request was asked, before the API took
// it: the alive opens the producer's gap anew while the recovery is out, which still covers
// it. Silent for the twenty-five seconds after the API took the request, it is given up, and
// the one asked for again starts where the given-up one started.
func TestMachine_AnUnsubscribedAliveBeforeTheApiTookAClampedRecoveryDoesNotMoveWhereItIsAskedAgainFrom(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.advance(time.Second)
	f.unsubscribed(live)
	f.accept(clamped)
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "asked for again")
	expectTime(t, again.after, clamped.after, "from where the given-up recovery asked")
}

// The clamped recovery of the producer's own gap is in flight when session 1's queue is lost,
// and it is given up with it. The session then closes, so that only the producer's gap is left
// of the recovery's, and the one asked for again, which session 2 awaits, starts where the
// given-up one started, not at the window's edge as it is then.
func TestMachine_AClampedRecoveryGivenUpForALostQueueAsksAgainFromWhereItAskedOnceTheSessionClosed(t *testing.T) {
	f, clamped := clampedFeed(t, 1, 2)
	f.accept(clamped)
	f.advance(10 * time.Second)
	f.lost(1)
	f.close(1)
	expect(t, f.m.byID[live].active == nil || f.m.byID[live].active.requestID != clamped.requestID, true, "given up")
	f.runWithAlives(10 * time.Second)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "asked for again")
	expectTime(t, again.after, clamped.after, "from where the given-up recovery asked")
}

// The clamped recovery of the producer's own gap has the session's reset under way, and takes
// longer than the maximum recovery time (thirty seconds here): it is given up, not failed, so
// that the recovery asked for once the reset is done asks from where it started, not from the
// window's edge as it is then.
func TestMachine_AClampedRecoveryGivenUpForTheMaximumTimeWithAResetUnderWayAsksAgainFromWhereItAsked(t *testing.T) {
	settings := defaultSettings()
	settings.maxRecoveryTime = 30 * time.Second
	f := newFeedWith(t, settings, 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	clamped := f.lastSnapshot(live)
	f.accept(clamped)
	f.m.session(sid(1)).underway = 1
	f.runWithAlives(31 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.m.session(sid(1)).underway = 0
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != clamped.requestID, true, "asked for again")
	expectTime(t, again.after, clamped.after, "from where the given-up recovery asked")
}

// Only the session's lane has a gap older than the window, the producer's own gap none: the
// client enabled the producer seventy minutes after its start, and the first alive, stamped five
// seconds ahead, asks for the lane's gap from the window's edge. The API takes the request and
// the producer then goes silent, so that it is given up: the one asked for again asks from where
// the given-up one started, not from the edge as it is then.
func TestMachine_AClampedRecoveryOfALaneGapAloneGivenUpAtSilenceAsksAgainFromWhereItAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(70 * time.Minute)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	first := f.lastSnapshot(live)
	expect(t, f.m.byID[live].gap == nil, true, "the producer has no gap of its own")
	f.accept(first)
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}

// A clamped recovery, accepted, whose snapshot_complete never comes, ends at the maximum
// recovery time (thirty seconds here, the window an hour, the snapshot-complete timeout longer)
// while its start is well inside the window. The maximum recovery time is a give-up that
// keeps where the recovery asked: the recovery that asks again starts
// no later than it did.
func TestMachine_MaxRecoveryTimeOfAClampedRecoveryIsAskedAgainFromWhereItAsked(t *testing.T) {
	settings := defaultSettings()
	settings.maxRecoveryTime = 30 * time.Second
	settings.snapshotCompleteTimeout = 30 * time.Minute
	f := newFeedWith(t, settings, 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	first := f.lastSnapshot(live)
	expect(t, first.after.After(f.m.byID[live].gap.from), true, "clamped")
	f.accept(first)
	for range 500 {
		if f.lastSnapshot(live).requestID != first.requestID {
			break
		}
		f.runWithAlives(time.Second)
	}
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked again after the maximum recovery time")
	low := f.m.byID[live].earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, first.after.Before(low), false, "the first start is still inside the window")
	expect(t, !again.after.After(first.after), true,
		fmt.Sprintf("no later than where the recovery asked: asked again from %s, it asked from %s", again.after.Sub(f.start), first.after.Sub(f.start)))
}

// clampedEndsInside is a window of an hour and two sessions that take the live producer's
// alive: the first recovery, clamped to the window, is accepted and its snapshot_complete never
// comes. The settings end it while its start is inside the window; the recovery that asks again
// is returned with the first, and the machine at the moment it asked.
func clampedEndsInside(t *testing.T, settings recoverySettings) (f *feed, first, again snapshotRequest) {
	t.Helper()
	f = newFeedWith(t, settings, 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(10 * time.Second)
	f.advance(70 * time.Minute)
	f.alive(live)
	f.sessionAlive(1, live)
	f.sessionAlive(2, live)
	first = f.lastSnapshot(live)
	expect(t, first.after.After(f.m.byID[live].gap.from), true, "clamped")
	f.accept(first)
	for range 500 {
		if f.lastSnapshot(live).requestID != first.requestID {
			break
		}
		f.runWithAlives(time.Second)
	}
	again = f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked again")
	low := f.m.byID[live].earliestNow(f.stamp()).Add(-time.Hour)
	expect(t, first.after.Before(low), false, "the first start is still inside the window")
	return f, first, again
}

// A clamped recovery, accepted, whose snapshot_complete never comes, ends at the
// snapshot-complete deadline (twenty seconds here, the maximum recovery time longer) while its
// start is still inside the window: the recovery that asks again starts no later than it did,
// not from the edge as it is then.
func TestMachine_SnapshotCompleteTimeoutOfAClampedRecoveryIsAskedAgainFromWhereItAsked(t *testing.T) {
	settings := defaultSettings()
	settings.snapshotCompleteTimeout = 20 * time.Second
	_, first, again := clampedEndsInside(t, settings)
	expectTime(t, again.after, first.after, "from where the timed-out recovery asked")
}

// The same for the maximum recovery time (thirty seconds here, the snapshot-complete timeout
// longer): the plain branch that ends the recovery keeps where it asked too.
func TestMachine_MaxRecoveryTimeBranchOfAClampedRecoveryIsAskedAgainFromWhereItAsked(t *testing.T) {
	settings := defaultSettings()
	settings.maxRecoveryTime = 30 * time.Second
	settings.snapshotCompleteTimeout = 30 * time.Minute
	_, first, again := clampedEndsInside(t, settings)
	expectTime(t, again.after, first.after, "from where the recovery asked")
}
