package recovery

import (
	"testing"
	"time"
)

// The resume point is the zero time while any state exists from which the machine could still
// come to ask a full snapshot (owesFullSnapshot, a superset predicate): a needless full snapshot
// after a restart is acceptable, a timed point that can skip state is not.

// closedPoint closes the feed cleanly and returns the point published for pre; it must exist.
func closedPoint(t *testing.T, f *feed, sessions ...int) time.Time {
	t.Helper()
	f.m.publishResumePoints()
	f.m.beginClosing()
	f.m.publishResumePoints()
	for _, n := range sessions {
		f.close(n)
	}
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point published")
	}
	return point
}

// A session opened during a later full snapshot has missedFull and no gap. The snapshot ends
// (not awaited for it), and the lane is quiet or becomes genuinely late: catching up would open
// a gap that asks a full snapshot, so the point stays the zero time whichever it is.
func TestResumePointZeroWhileALaneMissedAFullSnapshot(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := map[bool]string{false: "quiet lane", true: "genuinely late lane"}[late]
		t.Run(name, func(t *testing.T) {
			f, p, l := secondFullInFlight(t)
			f.complete(p, 1)
			f.complete(l, 1)
			f.advance(10 * time.Second)
			f.alive(pre)
			f.alive(live)
			if late {
				f.live(2, pre, 40*time.Second)
			}
			ln := f.m.session(sid(2)).lane(pre)
			if !ln.missedFull || ln.gap != nil || ln.lateSet != late || ln.lateAsked.fullSnapshot() {
				t.Fatalf("setup: missedFull=%v gap=%+v late=%v lateAsked=%v", ln.missedFull, ln.gap, ln.lateSet, ln.lateAsked)
			}
			if tr := f.m.byID[pre]; f.m.asksFullSnapshot(tr) || !f.m.owesFullSnapshot(tr) {
				t.Fatalf("setup: asks=%v owes=%v, want missedFull alone to owe", f.m.asksFullSnapshot(tr), f.m.owesFullSnapshot(tr))
			}
			point := closedPoint(t, f, 1, 2)
			if first := restartFirstRequest(t, point); !point.IsZero() || !first.after.IsZero() {
				t.Errorf("point %s, restart asks %s: want the zero time and a full snapshot", fmtTime(point), fmtTime(first.after))
			}
		})
	}
}

// A genuinely late alive is held while an earlier message awaits settlement, and a full snapshot
// completes before the alive is judged: the lane has the full snapshot's jump and nothing in
// lateAsked yet. The lane's checkpoint is a time. A clean close then must publish the zero time.
func TestResumePointZeroWhileALateAliveIsHeldOverACompletedFullSnapshot(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.close(2) // session 2's missedFull is no holder here
	f.accept(p)
	f.accept(l)
	f.snapshotCompleteReceived(1, pre, p.requestID)
	f.advance(time.Second)
	// the late alive is taken after the marker and held: a message taken before it is not reported
	at := f.now().Add(-time.Minute)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	f.markerSettled(1, pre, p.requestID)
	f.snapshotComplete(1, live, l.requestID)
	ln := f.m.session(sid(1)).lane(pre)
	if len(ln.held) != 1 || ln.lateAsked.fullSnapshot() || ln.gap != nil || ln.missedFull || ln.checkpoint.IsZero() {
		t.Fatalf("setup: held=%d lateAsked=%v gap=%+v missedFull=%v checkpoint=%s", len(ln.held), ln.lateAsked, ln.gap, ln.missedFull, fmtTime(ln.checkpoint))
	}
	if tr := f.m.byID[pre]; tr.active != nil || f.m.asksFullSnapshot(tr) {
		t.Fatalf("setup: the full snapshot is not complete or still asked")
	}
	point := closedPoint(t, f, 1)
	if first := restartFirstRequest(t, point); !point.IsZero() || !first.after.IsZero() {
		t.Errorf("point %s, restart asks %s: want the zero time and a full snapshot", fmtTime(point), fmtTime(first.after))
	}
}

// The client's start X is set after the first full snapshot was refused, a new subscription opens
// during the backoff, and the original one closes. The owed zero goes with the closed session: the
// remaining lane starts from X, never later, the client's own statement of what it has processed.
func TestNewSubscriptionDuringBackoffStartsFromTheClientStart(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	req := f.lastSnapshot(pre)
	f.refuse(req)
	x := f.now().Add(-20 * time.Minute)
	f.m.rewind(pre, x, f.stamp())
	f.open(2, all)
	ln := f.m.session(sid(2)).lane(pre)
	if ln.gap == nil || ln.gap.from.IsZero() || ln.gap.from.After(x) {
		t.Fatalf("the new lane's gap %+v, want a start no later than the client start %s", ln.gap, fmtTime(x))
	}
	if !ln.checkpoint.Equal(ln.gap.from) || ln.checkpoint.After(x) {
		t.Fatalf("the new lane's checkpoint %s, want %s no later than %s", fmtTime(ln.checkpoint), fmtTime(ln.gap.from), fmtTime(x))
	}
}
