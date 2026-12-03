package recovery

import (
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
