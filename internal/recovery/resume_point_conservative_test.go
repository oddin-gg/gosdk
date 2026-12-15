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

// A session opened during a later full snapshot has missedFull and no gap. Once the snapshot ends
// (not awaited for it) a quiet lane keeps the timed point (it starts at "now" and loses nothing);
// a lane that is genuinely late, holds a late alive not judged yet, or has a gap could come to ask
// a full snapshot, so the point is the zero time.
func TestResumePointWithAMissedFullSnapshotLane(t *testing.T) {
	cases := []struct {
		name  string
		do    func(t *testing.T, f *feed)
		owed  bool
		check func(t *testing.T, ln *lane)
	}{
		{"quiet lane", func(t *testing.T, f *feed) {}, false, func(t *testing.T, ln *lane) {
			if ln.gap != nil || ln.lateSet || len(ln.held) != 0 {
				t.Fatalf("setup: gap=%+v late=%v held=%d", ln.gap, ln.lateSet, len(ln.held))
			}
		}},
		{"genuinely late lane", func(t *testing.T, f *feed) { f.live(2, pre, 40*time.Second) }, true, func(t *testing.T, ln *lane) {
			if !ln.lateSet || ln.gap != nil || ln.lateAsked.fullSnapshot() {
				t.Fatalf("setup: late=%v gap=%+v lateAsked=%v", ln.lateSet, ln.gap, ln.lateAsked)
			}
		}},
		{"late alive held", func(t *testing.T, f *feed) {
			at := f.now().Add(-time.Minute)
			f.m.sessionAlive(sid(2), f.gen(2), pre, at, at, f.stamp(), true, true)
		}, true, func(t *testing.T, ln *lane) {
			if len(ln.held) != 1 || ln.lateSet || ln.gap != nil {
				t.Fatalf("setup: held=%d late=%v gap=%+v", len(ln.held), ln.lateSet, ln.gap)
			}
		}},
		{"lane with a gap", func(t *testing.T, f *feed) {
			f.lost(2)
			f.reopened(2)
		}, true, func(t *testing.T, ln *lane) {
			if ln.gap == nil {
				t.Fatalf("setup: no gap")
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, p, l := secondFullInFlight(t)
			f.complete(p, 1)
			f.complete(l, 1)
			f.advance(10 * time.Second)
			f.alive(pre)
			f.alive(live)
			c.do(t, f)
			ln := f.m.session(sid(2)).lane(pre)
			if !ln.missedFull {
				t.Fatalf("setup: missedFull is not set")
			}
			c.check(t, ln)
			if tr := f.m.byID[pre]; f.m.owesFullSnapshot(tr) != c.owed {
				t.Fatalf("owesFullSnapshot = %v, want %v", f.m.owesFullSnapshot(tr), c.owed)
			}
			point := closedPoint(t, f, 1, 2)
			if point.IsZero() != c.owed {
				t.Errorf("point %s, zero = %v, want %v", fmtTime(point), point.IsZero(), c.owed)
			}
			if c.owed {
				if first := restartFirstRequest(t, point); !first.after.IsZero() {
					t.Errorf("restart asks %s, want a full snapshot", fmtTime(first.after))
				}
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
// during the backoff, and the original one closes. Design decision: an obligation (the owed zero)
// belongs to a lane. When the lane's session closes, its obligation goes with it, like its gap;
// the remaining subscription starts no later than the client's own start X, the client's
// statement of what it has processed. A full snapshot stays owed to a lane until one completes
// for it or the lane's session closes.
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
	// the owed zero is session 1's obligation: while it is open it is still asked
	checkResume(t, f, pre, "the original session still open")
	if got, ok := f.resume(pre); !ok || !got.IsZero() {
		t.Fatalf("with session 1 open the point is %s (%v), want the zero time", fmtTime(got), ok)
	}
	f.close(1)
	if one := f.m.session(sid(1)); one != nil {
		t.Fatal("setup: session 1 is open")
	}
	next := askedAfter(t, f, pre, req)
	if next.after.IsZero() || next.after.After(x) {
		t.Fatalf("the request after session 1 closed asks %s, want a timed start no later than the client start %s", fmtTime(next.after), fmtTime(x))
	}
	checkResume(t, f, pre, "the remaining subscription")
	if got, ok := f.resume(pre); !ok || got.IsZero() || got.After(x) {
		t.Fatalf("the point after session 1 closed is %s (%v), want a time no later than %s", fmtTime(got), ok, fmtTime(x))
	}
}
