package recovery

import (
	"errors"
	"testing"
	"time"
)

// unsubscribedFull: cold start, the first request is a full snapshot, a second unsubscribed alive
// renumbers the producer's gap it covers (the zero is stripped while it is in flight).
func unsubscribedFull(t *testing.T, alivesMore int) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.unsubscribed(pre)
	p := f.lastSnapshot(pre)
	if !p.after.IsZero() {
		t.Fatalf("setup: first request is a start %s", fmtTime(p.after))
	}
	for range 1 + alivesMore {
		f.clock.advance(time.Second)
		f.unsubscribed(pre)
	}
	if f.m.byID[pre].active == nil || f.m.byID[pre].active.requestID != p.requestID {
		t.Fatalf("setup: the full snapshot is not in flight")
	}
	tr := f.m.byID[pre]
	if tr.gap == nil || tr.gap.renumberedFrom == nil || tr.gap.asked.fullSnapshot() {
		t.Fatalf("setup: the producer's gap is not renumbered with its zero deferred: %+v", tr.gap)
	}
	// the cold-start lane's gap starts at the zero time and asks a full snapshot on its own,
	// which would hide a producer's gap that lost its zero: it starts where the producer's does
	l := f.m.session(sid(1)).lane(pre)
	l.gap.from, l.checkpoint = tr.gap.from, tr.gap.from
	checkResume(t, f, pre, "after renumbering")
	return f, p
}

// producerZeroBack says the producer's gap, which a recovery's renumbering stripped the zero
// of, has it back and no deferral left: the end of that recovery put it there, the lane's gap
// being timed.
func producerZeroBack(t *testing.T, f *feed, what string) {
	t.Helper()
	g := f.m.byID[pre].gap
	if g == nil || !g.asked.fullSnapshot() || g.renumberedFrom != nil {
		t.Errorf("%s: the producer's gap after the end: %+v, want the zero back and no deferral", what, g)
	}
}

func expectFullNext(t *testing.T, f *feed, first snapshotRequest, what string) snapshotRequest {
	t.Helper()
	n := askedAfter(t, f, pre, first)
	if !n.after.IsZero() {
		t.Errorf("%s: the request after is a start %s, want a full snapshot", what, fmtTime(n.after))
	}
	checkResume(t, f, pre, what)
	return n
}

func TestFullAgain_RenumberedThenRefused(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.refuse(p)
	producerZeroBack(t, f, "refused")
	expectFullNext(t, f, p, "refused")
}

func TestFullAgain_RenumberedThenAcceptedTimedOut(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.accept(p)
	f.runWithAlives(8 * time.Minute)
	if f.m.byID[pre].active != nil && f.m.byID[pre].active.requestID == p.requestID {
		t.Fatalf("not timed out")
	}
	producerZeroBack(t, f, "timed out")
	expectFullNext(t, f, p, "timed out")
}

func TestFullAgain_RenumberedThenConnectionDrops(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.accept(p)
	f.connectionDown()
	if a := f.m.byID[pre].active; a != nil && a.requestID == p.requestID {
		t.Fatalf("still active after connection down")
	}
	f.m.connectionUp()
	f.alive(pre)
	expectFullNext(t, f, p, "connection drop")
}

func TestFullAgain_RenumberedThenQueueLost(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.accept(p)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	expectFullNext(t, f, p, "queue lost")
}

func TestFullAgain_RenumberedThenDisabled(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.accept(p)
	f.advance(time.Second)
	f.cat.setDisabled(pre, true)
	f.advance(time.Second)
	f.cat.setDisabled(pre, false)
	f.advance(time.Second)
	f.alive(pre)
	expectFullNext(t, f, p, "disable/enable")
}

func TestFullAgain_TwoRenumberingsGivenUp(t *testing.T) {
	for _, end := range []string{"lost", "refused", "complete"} {
		f, p := unsubscribedFull(t, 1)
		switch end {
		case "lost":
			f.lost(1)
			f.reopened(1)
			f.alive(pre)
			expectFullNext(t, f, p, end)
		case "refused":
			f.refuse(p)
			expectFullNext(t, f, p, end)
		case "complete":
			f.complete(p, 1)
			n := askedAfter(t, f, pre, p)
			if n.after.IsZero() {
				t.Errorf("two renumberings, completed: full snapshot again, want timed")
			}
		}
	}
}

// renumbering after the full snapshot was accepted and the producer says unsubscribed: it
// is given up in the same alive, the zero must be back.
func TestFullAgain_RenumberedAcceptedThenUnsubscribedGivesUp(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.accept(p)
	f.clock.advance(time.Second)
	f.unsubscribed(pre)
	expectFullNext(t, f, p, "accepted+unsubscribed")
}

// the retry waits in backoff (refused), another unsubscribed alive arrives while no recovery is active
func TestFullAgain_UnsubscribedWhileRetryInBackoff(t *testing.T) {
	f, p := unsubscribedFull(t, 0)
	f.refuse(p)
	if f.m.byID[pre].active != nil {
		t.Fatalf("still active")
	}
	f.clock.advance(time.Second)
	f.unsubscribed(pre)
	f.clock.advance(time.Second)
	f.unsubscribed(pre)
	expectFullNext(t, f, p, "unsubscribed in backoff")
}

// a rewind (client start) while the full snapshot is in flight after the producer gap was renumbered
func TestFullAgain_RewindAfterRenumbering(t *testing.T) {
	for _, end := range []string{"complete", "lost", "refused"} {
		f, p := unsubscribedFull(t, 0)
		f.clock.advance(time.Second)
		f.m.rewind(pre, f.now().Add(-time.Second), f.stamp())
		checkResume(t, f, pre, "after rewind")
		switch end {
		case "complete":
			f.complete(p, 1)
			n := askedAfter(t, f, pre, p)
			if n.after.IsZero() {
				t.Errorf("rewind+complete: full again")
			}
		case "lost":
			f.lost(1)
			f.reopened(1)
			f.alive(pre)
			expectFullNext(t, f, p, end)
		case "refused":
			f.refuse(p)
			expectFullNext(t, f, p, end)
		}
	}
}

// after the covering recovery completed, an unrelated gap is timed; the net neither lags nor resets
func TestFullAgain_NoStaleZeroAfterRenumberedComplete(t *testing.T) {
	f, p := unsubscribedFull(t, 1)
	f.complete(p, 1)
	n := askedAfter(t, f, pre, p)
	f.complete(n, 1)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.clock.advance(5 * time.Second)
	f.unsubscribed(pre)
	f.clock.advance(5 * time.Second)
	f.alive(pre)
	again := askedAfter(t, f, pre, n)
	if again.after.IsZero() {
		t.Errorf("unrelated gap asked a full snapshot")
	}
	tr := f.m.byID[pre]
	if tr.gap != nil && tr.gap.asked.fullSnapshot() {
		t.Errorf("stale zero on producer gap")
	}
}

// the client sets a start (reseed) on a producer whose first full snapshot is in flight: the lane's
// gap is renumbered and its zero stripped; every way the full snapshot can end without completing
// must ask a full snapshot again (session 1 got nothing)
func TestFullAgain_ReseedOverFirstFullEnds(t *testing.T) {
	for _, end := range []string{"refused", "lost", "timeout", "connection", "disabled", "refused-after-accept"} {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(live)
		p := f.lastSnapshot(live)
		if end == "timeout" || end == "lost" || end == "connection" || end == "disabled" || end == "refused-after-accept" {
			f.accept(p)
		}
		f.clock.advance(time.Second)
		f.live(1, live, 0)
		f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
		g := f.m.session(sid(1)).lane(live).gap
		if f.m.byID[live].active == nil || g == nil || g.renumberedFrom == nil {
			t.Fatalf("%s: setup: not renumbered", end)
		}
		var n snapshotRequest
		switch end {
		case "refused":
			f.refuse(p)
		case "lost":
			f.lost(1)
			f.reopened(1)
			f.alive(live)
		case "timeout":
			f.runWithAlives(8 * time.Minute)
		case "connection":
			f.connectionDown()
			f.m.connectionUp()
			f.alive(live)
		case "disabled":
			f.advance(time.Second)
			f.cat.setDisabled(live, true)
			f.advance(time.Second)
			f.cat.setDisabled(live, false)
			f.advance(time.Second)
			f.alive(live)
		case "refused-after-accept":
			f.refuse(p)
			// a refusal after the acceptance is ignored: the request is still the one in flight
			// and its deferred zero is intact; only the timeout ends it
			if a := f.m.byID[live].active; a == nil || a.requestID != p.requestID {
				t.Fatalf("%s: the late refusal ended the request in flight", end)
			}
			if g := f.m.session(sid(1)).lane(live).gap; g == nil || g.renumberedFrom == nil {
				t.Fatalf("%s: the late refusal took the deferred zero off the gap", end)
			}
			f.runWithAlives(8 * time.Minute)
		}
		n = askedAfter(t, f, live, p)
		if !n.after.IsZero() {
			t.Errorf("%s: the request after is a start %s, want a full snapshot (session 1 got no snapshot)", end, fmtTime(n.after))
		}
		got, ok := f.resume(live)
		if !ok || !got.IsZero() {
			t.Errorf("%s: resume %s %v, want the zero time while the full snapshot is owed", end, fmtTime(got), ok)
		}
	}
}

// A late take: the session saw the complete, then takes a delivery older than the lane checkpoint
// the snapshot set. The late start is that checkpoint and asks no zero (the snapshot was taken
// before it), and the request after it is timed, from no later than the late start.
func TestFullAgain_LateTakeOlderThanTheFullSnapshot(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	if !first.after.IsZero() {
		t.Fatalf("setup: first request is a start")
	}
	f.complete(first, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	l := f.m.session(sid(2)).lane(pre)
	f.live(2, pre, 9*time.Second) // generated 1 s after the first request: in order, on time
	f.advance(time.Second)
	cp := l.checkpoint
	f.live(2, pre, 5*time.Minute) // older than the checkpoint: out of order by 5 minutes
	if !l.lateSet || !l.genuine {
		t.Fatalf("late %v genuine %v: want a late lane", l.lateSet, l.genuine)
	}
	// the snapshot and its marker came off the queue before the take: nothing of them was dropped
	if l.lateAsked.fullSnapshot() {
		t.Errorf("the late start asks %v: the full snapshot was taken before it", l.lateAsked)
	}
	expectTime(t, l.lateFrom, cp, "the late start is the checkpoint before the take")
	n := len(f.snapshots(pre))
	if !f.bothTake(120, 0, func() bool { return len(f.snapshots(pre)) > n }) {
		t.Fatalf("no request once the lane is on time again")
	}
	next := f.lastSnapshot(pre)
	if next.after.IsZero() {
		t.Errorf("the request after the late lane is a full snapshot, want a timed start")
	}
	if next.after.After(cp) {
		t.Errorf("the request starts at %s, after the late start %s", fmtTime(next.after), fmtTime(cp))
	}
	checkResume(t, f, pre, "late take")
}

// Every end of a first full snapshot whose zero renumbering deferred, but its completion, asks
// a full snapshot again; its completion leaves no zero. Two sources of the renumbering: the
// producer's gap joined by a later unsubscribed alive, and a lane's gap joined by a start the
// client set.
func TestFullAgain_EveryEndOfARenumberedFullSnapshot(t *testing.T) {
	setups := []struct {
		name string
		make func(*testing.T) (*feed, snapshotRequest, int)
	}{
		{"unsubscribed alive", func(t *testing.T) (*feed, snapshotRequest, int) {
			f, p := unsubscribedFull(t, 0)
			return f, p, pre
		}},
		{"client start", func(t *testing.T) (*feed, snapshotRequest, int) {
			f := newFeed(t)
			f.open(1, all)
			f.startFeed()
			f.alive(live)
			p := f.lastSnapshot(live)
			f.clock.advance(time.Second)
			f.live(1, live, 0)
			f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
			if g := f.m.session(sid(1)).lane(live).gap; f.m.byID[live].active == nil || g == nil || g.renumberedFrom == nil {
				t.Fatalf("setup: not renumbered")
			}
			return f, p, live
		}},
	}
	ends := []struct {
		name string
		do   func(f *feed, p snapshotRequest, id int)
		full bool // asks a full snapshot again
	}{
		{"refused", func(f *feed, p snapshotRequest, id int) { f.m.answered(p.requestID, errors.New("503")) }, true},
		{"timed out", func(f *feed, p snapshotRequest, id int) { f.accept(p); f.runWithAlives(8 * time.Minute) }, true},
		{"queue lost", func(f *feed, p snapshotRequest, id int) {
			f.accept(p)
			f.lost(1)
			f.reopened(1)
			f.alive(id)
		}, true},
		{"connection dropped", func(f *feed, p snapshotRequest, id int) {
			f.accept(p)
			f.connectionDown()
			f.m.connectionUp()
			f.alive(id)
		}, true},
		{"completed", func(f *feed, p snapshotRequest, id int) { f.accept(p); f.complete(p, 1) }, false},
	}
	for _, s := range setups {
		for _, e := range ends {
			t.Run(s.name+"/"+e.name, func(t *testing.T) {
				f, p, id := s.make(t)
				e.do(f, p, id)
				tr := f.m.byID[id]
				if tr.active != nil && tr.active.requestID == p.requestID {
					t.Fatalf("the recovery did not end")
				}
				if !e.full {
					zero := func(g *gap) bool { return g != nil && (g.asked.fullSnapshot() || g.renumberedFrom != nil) }
					if zero(tr.gap) || zero(tr.rewind) || zero(f.m.session(sid(1)).lane(id).gap) {
						t.Errorf("a zero is left after the completion")
					}
					checkResume(t, f, id, e.name)
					return
				}
				n := askedAfter(t, f, id, p)
				if !n.after.IsZero() {
					t.Errorf("asked a start %s, want a full snapshot", fmtTime(n.after))
				}
				checkResume(t, f, id, e.name)
			})
		}
	}
}

// A recovered producer, a single timed lane gap whose asked starts alone require a full snapshot
// (a queue lost over the completion's replay), and a disable and enable of the producer while that
// full snapshot is in flight renumber the gap: refused, the zero is back and the gap asks it again;
// completed, the zero is gone. The marker of the renumbering is cleared either way (i13).
func TestFullAgain_RenumberedLaneGapOfARecoveredProducer(t *testing.T) {
	for _, end := range []string{"refused", "completed"} {
		t.Run(end, func(t *testing.T) {
			f := upWith(t, all)
			f.advance(time.Second)
			f.live(1, pre, 0)
			f.advance(time.Second)
			// a gap from a time that asks the zero of a full snapshot it was owed
			tr := f.m.byID[pre]
			l := f.m.session(sid(1)).lane(pre)
			l.gap = f.m.openGap(nil, f.now().Add(-time.Second), false, causeSessionOpened)
			l.gap.asked = starts(nil).with(time.Time{})
			f.m.markDown(tr, causeSessionOpened)
			f.m.maybeRequest(tr, f.m.mono())
			p := f.lastSnapshot(pre)
			if !p.after.IsZero() || tr.active == nil || tr.active.requestID != p.requestID {
				t.Fatalf("setup: no full snapshot in flight (%s)", fmtTime(p.after))
			}
			if end != "refused" {
				f.accept(p)
			}
			f.advance(time.Second)
			f.cat.setDisabled(pre, true)
			f.advance(time.Second)
			f.cat.setDisabled(pre, false)
			f.advance(time.Second)
			g := l.gap
			if g.renumberedFrom == nil || g.asked.fullSnapshot() {
				t.Fatalf("setup: the gap is not renumbered with its zero deferred: %+v", g)
			}
			if end == "refused" {
				f.refuse(p)
			} else {
				f.complete(p, 1)
			}
			if g.renumberedFrom != nil {
				t.Errorf("%s: the renumbering marker is left", end)
			}
			if l.gap != nil && l.gap != g {
				t.Fatalf("%s: the lane's gap was replaced", end)
			}
			switch end {
			case "refused":
				if g.asked.fullSnapshot() == false {
					t.Errorf("refused: the zero is not back: %v", g.asked)
				}
				if n := askedAfter(t, f, pre, p); !n.after.IsZero() {
					t.Errorf("refused: the retry is a start %s, want a full snapshot", fmtTime(n.after))
				}
			case "completed":
				if g.asked.fullSnapshot() {
					t.Errorf("completed: the zero is left: %v", g.asked)
				}
			}
			checkResume(t, f, pre, end)
		})
	}
}
