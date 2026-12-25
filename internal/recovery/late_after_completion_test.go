package recovery

import (
	"slices"
	"testing"
	"time"
)

// lanePastARecoveryStart is a feed of two sessions where session 2 loses its queue at its
// older checkpoint x and the recovery asked for it is in flight from x, while session 1's
// checkpoint is already past x.
func lanePastARecoveryStart(t *testing.T) (*feed, time.Time, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(5 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.live(2, pre, 0)
	f.advance(5 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.live(1, pre, 0)
	x := laneOf(f, 2, pre).checkpoint
	if !laneOf(f, 1, pre).checkpoint.After(x) {
		t.Fatalf("setup: session 1's checkpoint %s is not past session 2's %s",
			fmtTime(laneOf(f, 1, pre).checkpoint), fmtTime(x))
	}
	f.lost(2)
	f.reopened(2)
	f.alive(pre)
	f.advance(10 * time.Millisecond)
	req := f.lastSnapshot(pre)
	if req.after.IsZero() || !req.after.Equal(x) || f.inFlight(pre) == 0 {
		t.Fatalf("setup: the recovery is %s (in flight %d), want a timed start at %s",
			fmtTime(req.after), f.inFlight(pre), fmtTime(x))
	}
	return f, x, req
}

// A delivery taken while a timed recovery from x is in flight, handled after the recovery
// completed (the marker first) and late beyond the maximum inactivity: the lane's late start
// keeps x, though x lies before the checkpoint the completion moved the lane to. The
// published resume point is no later than x, and once the lane is on time again the next
// request asks from no later than x.
func TestLate_ALateDeliveryTakenDuringARecoveryKeepsItsStartAfterCompletion(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.advance(time.Second)
	f.complete(req, 1, 2)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "setup: the lane is not late yet")
	f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
	expect(t, l.lateSet, true, "the delivery is late")
	expect(t, l.repeat.set && l.repeat.at.Equal(x), true, "the late start keeps the recovery's start to repeat")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.After(x), false, "the point is no later than the recovery's start")
	f.alive(pre)
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	next := f.lastSnapshot(pre)
	expect(t, next.requestID != req.requestID, true, "asked again once the lane is on time")
	expect(t, next.after.After(x), false, "the next request asks from no later than the recovery's start")
}

// The control: a late delivery taken after the completion keeps the current behaviour, the
// completion's start is not added to the late start. It is held and judged when the session
// settles through a newer delivery, while the jump at or before its take is still kept.
func TestLate_ADeliveryTakenAfterTheCompletionKeepsNoEarlierStart(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	f.advance(time.Second)
	f.complete(req, 1, 2)
	f.advance(time.Millisecond)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "setup: the late alive is held, not judged yet")
	f.advance(time.Second)
	f.live(1, pre, 0)
	expect(t, l.lateSet, true, "the delivery is late")
	expect(t, slices.Contains(l.lateAsked, x), false, "a completion at or before the take is not kept")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.After(x), true, "the point stays at the lane's late start, past the recovery's start")
}
