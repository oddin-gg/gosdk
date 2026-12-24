package recovery

import (
	"testing"
	"time"
)

// A full snapshot is in flight and covers session 1's gap (its queue was lost). Then something joins
// the gap with another start and renumbers it (renumbering): the zero is deferred (renumberedFrom),
// off gap.asked. The full snapshot is still not complete for anyone, the client closes cleanly now.
// The restart from the published point must ask a full snapshot.
func TestResumePointZeroWhileDeferredZeroPending(t *testing.T) {
	triggers := map[string]func(f *feed){
		"second loss of the same session": func(f *feed) {
			f.lost(1)
			f.reopened(1)
		},
		"disable+enable": func(f *feed) {
			f.cat.setDisabled(pre, true)
			f.advance(time.Second)
			f.cat.setDisabled(pre, false)
			f.advance(time.Second)
		},
		"rewind to a time": func(f *feed) {
			f.m.rewind(pre, f.now().Add(-30*time.Minute), f.stamp())
		},
		"rewind to zero": func(f *feed) {
			f.m.rewind(pre, time.Time{}, f.stamp())
		},
		"silence then alive": func(f *feed) {
			f.runWithAlives(30 * time.Second)
			f.unsubscribed(pre)
			f.advance(40 * time.Second)
			f.m.tick()
			f.alive(pre)
		},
		"connection down/up": func(f *feed) {
			f.connectionDown()
			f.m.connectionUp()
		},
	}
	for name, trigger := range triggers {
		t.Run(name, func(t *testing.T) {
			f, _, _ := secondFullInFlight(t)
			trigger(f)
			f.m.publishResumePoints()
			f.m.beginClosing()
			f.m.publishResumePoints()
			f.close(1)
			f.close(2)
			point, ok := f.out.lastPoint(pre)
			if !ok {
				t.Fatal("no point")
			}
			if first := restartFirstRequest(t, point); !first.after.IsZero() {
				t.Errorf("full snapshot in flight and incomplete (gap renumbered by %q); point %s, restart's first request is the timed start %s", name, fmtTime(point), fmtTime(first.after))
			}
		})
	}
}

// A producer that has not completed a first recovery asks a full snapshot (no start). The client then
// sets a start X (rewind/reseed) while that first full snapshot is in flight vs after it was refused.
// reseed keeps the owed zero when the request ended without completing ("the start never removes
// it"), but defers it (renumberedFrom) while the request is still in flight, and the published point
// is the timed X meanwhile although the full snapshot is not complete for anybody.
func TestResumePointZeroWhenClientStartSetDuringFirstFullSnapshot(t *testing.T) {
	for _, mode := range []string{"in flight", "refused", "accepted"} {
		t.Run(mode, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			req := f.lastSnapshot(pre)
			if !req.after.IsZero() {
				t.Fatalf("setup: first request %s", fmtTime(req.after))
			}
			switch mode {
			case "refused":
				f.refuse(req)
			case "accepted":
				f.accept(req)
			}
			x := f.now().Add(-20 * time.Minute)
			f.m.rewind(pre, x, f.stamp())
			f.m.publishResumePoints()
			f.m.beginClosing()
			f.m.publishResumePoints()
			f.close(1)
			point, ok := f.out.lastPoint(pre)
			if !ok {
				t.Fatalf("%s: no point published", mode)
			}
			if first := restartFirstRequest(t, point); !first.after.IsZero() {
				t.Errorf("%s: first full snapshot never completed, client start set to %s meanwhile; point %s, restart asks timed %s", mode, fmtTime(x), fmtTime(point), fmtTime(first.after))
			}
		})
	}
}

// Session 2 is genuinely late while a full snapshot of the producer is in flight; the full snapshot
// completes while it is still late (the completion settles the zero the late start held), and the
// client closes cleanly in that state. The published point is a time, and a restart asks a timed
// start.
func TestResumePointTimedWhileLateLaneDoesNotKeepFullSnapshot(t *testing.T) {
	f, p := lateOverAFullInFlight(t)
	l := f.m.session(sid(2)).lane(pre)
	late := l.lateFrom
	if late.IsZero() {
		late = f.m.byID[pre].active.asOf
	}
	f.complete(p, 1, 2)
	f.m.publishResumePoints()
	if !l.lateSet || l.lateAsked.fullSnapshot() {
		t.Fatalf("setup: lane late=%v lateAsked=%v gap=%+v", l.lateSet, l.lateAsked, l.gap)
	}
	if l.gap != nil || l.missedFull || len(l.held) != 0 {
		t.Fatalf("setup: another holder of the zero: gap=%+v missedFull=%v held=%d", l.gap, l.missedFull, len(l.held))
	}
	if tr := f.m.byID[pre]; tr.gap != nil || tr.rewind != nil || f.m.asksFullSnapshot(tr) || f.m.owesFullSnapshot(tr) {
		t.Fatalf("setup: owes=%v asks=%v, want no full snapshot owed", f.m.owesFullSnapshot(tr), f.m.asksFullSnapshot(tr))
	}
	if got, ok := f.out.lastPoint(pre); !ok || got.IsZero() {
		t.Fatalf("published point %s (%v) while the lane is late, want a timed start", fmtTime(got), ok)
	}
	f.m.beginClosing()
	f.m.publishResumePoints()
	f.close(1)
	f.close(2)
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point")
	}
	if point.IsZero() {
		t.Errorf("late lane closes cleanly; point is the zero time, want a timed start")
	}
	if point.After(late) {
		t.Errorf("late lane closes cleanly; point %s is after its late start %s", fmtTime(point), fmtTime(late))
	}
	if first := restartFirstRequest(t, point); first.after.IsZero() {
		t.Errorf("late lane closes cleanly; point %s, restart asks a full snapshot, want a timed start", fmtTime(point))
	}
}

// every way an owed/in-flight full snapshot ends, with the point checked at a clean close both ways:
// owed -> zero point and a full snapshot after restart; not owed -> a timed point (no needless full),
// the other producer's point is never zero because of this one's.
func TestResumePointAfterEveryEndOfFullSnapshot(t *testing.T) {
	type tc struct {
		name    string
		do      func(t *testing.T, f *feed, p, l snapshotRequest)
		pre     bool // pre owed a full snapshot afterwards
		live    bool
		lenient bool
	}
	cases := []tc{
		{"nothing happens", func(t *testing.T, f *feed, p, l snapshotRequest) {}, true, true, false},
		{"refused", func(t *testing.T, f *feed, p, l snapshotRequest) { f.refuse(p) }, true, true, false},
		{"refused pre, completed live for all", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.refuse(p)
			f.complete(l, 1, 2)
		}, true, false, false},
		{"completed for session 1 only (2 opened mid-flight, lost nothing: owes nothing)", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.complete(p, 1)
			f.complete(l, 1)
		}, false, false, false},
		{"completed for session 1 only, 2 then loses its queue", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.complete(p, 1)
			f.complete(l, 1)
			f.lost(2)
			f.reopened(2)
		}, true, true, false},
		{"completed for all", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.complete(p, 1, 2)
			f.complete(l, 1, 2)
		}, false, false, false},
		{"discarded", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.accept(p)
			f.m.recoveryDiscarded(sid(1), pre, p.requestID)
		}, true, true, false},
		{"timeout (no snapshot_complete)", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.accept(p)
			f.accept(l)
			f.runWithAlives(6 * time.Minute)
		}, true, true, false},
		{"queue lost again", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.accept(p)
			f.lost(1)
			f.reopened(1)
		}, true, true, false},
		{"connection down/up", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.accept(p)
			f.connectionDown()
			f.m.connectionUp()
		}, true, true, false},
		{"disable+enable pre", func(t *testing.T, f *feed, p, l snapshotRequest) {
			f.cat.setDisabled(pre, true)
			f.advance(time.Second)
			f.cat.setDisabled(pre, false)
			f.advance(time.Second)
		}, true, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, p, l := secondFullInFlight(t)
			c.do(t, f, p, l)
			f.m.publishResumePoints()
			f.m.beginClosing()
			f.m.publishResumePoints()
			f.close(1)
			f.close(2)
			pp, pok := f.out.lastPoint(pre)
			lp, lok := f.out.lastPoint(live)
			if !pok || !lok {
				t.Fatalf("a point of every producer is published at the close: pre %v live %v", pok, lok)
			}
			if pp.IsZero() != c.pre {
				t.Errorf("pre point zero=%v (%s), want %v", pp.IsZero(), fmtTime(pp), c.pre)
			}
			if lp.IsZero() != c.live {
				t.Errorf("live point zero=%v (%s), want %v", lp.IsZero(), fmtTime(lp), c.live)
			}
		})
	}
}

// A gap of the producer itself or the client's rewind that a full snapshot in flight covered and
// that was renumbered (renumbering) has no zero in gap.asked, and the snapshot is complete for no
// one yet: the point stays the zero time.
func TestResumePointZeroWhileProducerOrRewindGapIsRenumbered(t *testing.T) {
	for _, own := range []string{"producer gap", "rewind"} {
		t.Run(own, func(t *testing.T) {
			f, p, _ := secondFullInFlight(t)
			tr := f.m.byID[pre]
			a := tr.active
			if a == nil || a.requestID != p.requestID {
				t.Fatal("no full snapshot in flight")
			}
			for _, s := range f.m.sessions {
				if l := s.lane(pre); l != nil {
					l.gap, l.missedFull = nil, false // the lanes owe nothing of their own here
				}
			}
			g := &gap{from: f.now().Add(-time.Minute), seq: a.covers}
			if own == "rewind" {
				tr.rewind = g
			} else {
				tr.gap = g
			}
			f.m.renumbering(tr, g)
			g.seq = a.covers + 1
			f.m.publishResumePoints()
			if point, ok := f.out.lastPoint(pre); !ok || !point.IsZero() {
				t.Errorf("point %s while the full snapshot in flight is complete for no one, want the zero time", fmtTime(point))
			}
		})
	}
}

// With no session opened mid-flight nothing is missed: once the full snapshot completes for the
// only session the point is a time again (no needless zero), and a transition from the timed
// point published before to an owed full snapshot replaces it.
func TestResumePointTimedThenOwedThenTimedAgain(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	timed, ok := f.resume(pre)
	if !ok || timed.IsZero() {
		t.Fatalf("the point after the first full snapshot is %s (%v), want a time", fmtTime(timed), ok)
	}
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	f.alive(live)
	p := f.lastSnapshot(pre)
	if !p.after.IsZero() {
		t.Fatalf("setup: the second request is a start %s", fmtTime(p.after))
	}
	owed, ok := f.resume(pre)
	if !ok || !owed.IsZero() {
		t.Fatalf("the point while a full snapshot is owed is %s (%v), want the zero time replacing %s", fmtTime(owed), ok, fmtTime(timed))
	}
	if pts := f.out.pointsOf(pre); len(pts) < 2 || pts[len(pts)-2].IsZero() || !pts[len(pts)-1].IsZero() {
		t.Fatalf("points %v: want a timed point followed by the zero", pts)
	}
	f.complete(p, 1)
	f.complete(f.lastSnapshot(live), 1)
	again, ok := f.resume(pre)
	if !ok || again.IsZero() {
		t.Fatalf("the point after the full snapshot completed is %s (%v), want a time", fmtTime(again), ok)
	}
}
