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
