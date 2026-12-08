package recovery

import (
	"testing"
	"time"
)

// laneGapClamped has a lane gap alone older than the window (the producer has none of its own):
// the client enabled the producer seventy minutes after its start, and the first alive, stamped
// five seconds ahead, asks for the lane's gap clamped to the window's edge. The API takes the
// request.
func laneGapClamped(t *testing.T, sessions ...int) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	for _, n := range sessions {
		f.open(n, all)
	}
	f.startFeed()
	f.clock.advance(2 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(70 * time.Minute)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	first := f.lastSnapshot(live)
	expect(t, f.m.byID[live].gap == nil, true, "the producer has no gap of its own")
	expect(t, first.after.After(laneOf(f, sessions[0], live).gap.from), true, "the recovery is clamped to the window")
	f.accept(first)
	expect(t, covered(f, sessions[0]), true, "the recovery covers the lane's gap")
	return f, first
}

func covered(f *feed, n int) bool {
	g, a := laneOf(f, n, live).gap, f.m.byID[live].active
	return g != nil && a != nil && g.seq <= a.covers
}

// A producer that has not completed a first recovery: the client sets a start earlier than the
// seed while the clamped recovery of the lane's gap is in flight. The lane's gap is renumbered
// to the new start, which the recovery does not cover, and keeps where the recovery asked: given
// up at silence, the one asked for again starts there, not at the window's edge as it is then.
func TestMachine_AStartSetWhileAClampedFirstRecoveryIsInFlightKeepsWhereItAsked(t *testing.T) {
	f, first := laneGapClamped(t, 1)
	expect(t, f.m.byID[live].everRecovered, false, "no recovery has completed")
	f.advance(time.Second)
	f.m.rewind(live, f.now().Add(-4*time.Hour), f.stamp())
	expect(t, covered(f, 1), false, "the renumbered gap is no longer covered")
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}

// A recovery the API took and the session dropped without reaching it ended long ago, a later
// one is in flight and covers the lane's gap, and the session's drop of the old one is only
// found now (recoveryDiscarded): the retry joins and renumbers the gap the recovery in flight
// covers, and must keep where that one asked, which lies past the start of the old one, now out
// of the window.
func TestMachine_ARetryOfAnEndedRecoveryRenumberingAGapTheRecoveryInFlightCoversKeepsWhereItAsked(t *testing.T) {
	f, first := laneGapClamped(t, 1)
	// the alives go on, no snapshot_complete comes: each recovery times out, is asked for again,
	// and the first ones leave the window
	f.runWithAlives(61 * time.Minute)
	for id, n := f.lastSnapshot(live).requestID, 0; f.lastSnapshot(live).requestID == id && n < 2000; n++ {
		f.runWithAlives(time.Second)
	}
	second := f.lastSnapshot(live)
	expect(t, second.requestID != first.requestID, true, "asked again")
	f.accept(second)
	f.advance(5 * time.Second)
	expect(t, covered(f, 1), true, "the recovery in flight covers the lane's gap")
	old := 0
	for _, e := range f.m.byID[live].ended {
		if e.requestID != second.requestID && e.undelivered[sid(1)] && e.retry.after.Before(second.after.Add(-time.Minute)) {
			old = e.requestID
		}
	}
	expect(t, old != 0, true, "an ended recovery the session did not receive, from before the window")
	f.m.recoveryDiscarded(sid(1), live, old)
	expect(t, covered(f, 1), false, "the retry renumbered the gap")
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != second.requestID, true, "asked for again")
	expectTime(t, again.after, second.after, "from where the given-up recovery asked")
}
