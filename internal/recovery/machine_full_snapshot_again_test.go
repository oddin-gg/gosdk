package recovery

import (
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// A full snapshot that a session must get again is asked again as a full snapshot: a timed start
// cannot give what it carried, state older than the start.

// coldFullFeed: session 1 open, feed started, first alive: both producers ask a full snapshot.
// Session 2 opens after the requests and sees no snapshot_complete; session 1 completes them.
func coldFullFeed(t *testing.T, settings recoverySettings, window int, interest types.MessageInterest) (*feed, snapshotRequest, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, settings, window)
	f.open(1, interest)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	p, l := f.lastSnapshot(pre), f.lastSnapshot(live)
	if !p.after.IsZero() || !l.after.IsZero() {
		t.Fatalf("cold start did not ask a full snapshot: pre %s live %s", fmtTime(p.after), fmtTime(l.after))
	}
	f.open(2, interest)
	f.complete(p, 1)
	f.complete(l, 1)
	return f, p, l
}

// secondFullFeed: the producers are up by a cold full snapshot that session 1 saw; session 1
// loses its queue before it took a message (checkpoint 0), so a second full snapshot is asked for;
// session 2 opens while it is in flight, sees no snapshot_complete of it, session 1 does.
func secondFullFeed(t *testing.T, settings recoverySettings, window int) (*feed, snapshotRequest, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, settings, window)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	f.alive(live)
	p, l := f.lastSnapshot(pre), f.lastSnapshot(live)
	if !p.after.IsZero() || !l.after.IsZero() {
		t.Fatalf("second request not a full snapshot: pre %s live %s", fmtTime(p.after), fmtTime(l.after))
	}
	f.open(2, all)
	f.complete(p, 1)
	f.complete(l, 1)
	return f, p, l
}

// takesUntil: both sessions take live messages second by second with alives every 10 s.
func (f *feed) bothTake(seconds int, age2 time.Duration, until func() bool) bool {
	for range seconds {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			for _, p := range []int{pre, live} {
				f.alive(p)
				f.sessionAlive(1, p)
			}
		}
		f.live(1, pre, 0)
		f.live(1, live, 0)
		if age2 >= 0 {
			f.live(2, pre, age2)
			f.live(2, live, age2)
		}
		f.m.tick()
		if until != nil && until() {
			return true
		}
	}
	return false
}

func nextRequestAfterLoss(t *testing.T, f *feed, session int, full snapshotRequest) snapshotRequest {
	t.Helper()
	// only a request made after the loss counts, not one made before it
	before := len(f.snapshots(pre))
	f.lost(session)
	f.reopened(session)
	for range 40 {
		if len(f.snapshots(pre)) > before {
			break
		}
		f.runWithAlives(5 * time.Second)
	}
	if len(f.snapshots(pre)) <= before {
		t.Fatalf("no new request after the loss")
	}
	next := f.lastSnapshot(pre)
	if next.requestID == full.requestID {
		t.Fatalf("the request after the loss is the one before it")
	}
	return next
}

func TestFullSnapshotAgain_LostQueueOfASessionThatSawNoCompleteAsksFullSnapshot(t *testing.T) {
	for _, window := range []int{statefulWindow, 0} {
		f, p, _ := coldFullFeed(t, defaultSettings(), window, all)
		f.bothTake(30, -1, nil)
		next := nextRequestAfterLoss(t, f, 2, p)
		t.Logf("window %d: after a loss of session 2 (no complete seen): %s", window, fmtTime(next.after))
		if !next.after.IsZero() {
			t.Errorf("window %d: want a full snapshot, got a start %s", window, fmtTime(next.after))
		}
	}
}

func TestFullSnapshotAgain_LostQueueOfASessionOpenedDuringAFullSnapshotThatItDidNotSee(t *testing.T) {
	for _, window := range []int{statefulWindow, 0} {
		f, p, _ := secondFullFeed(t, defaultSettings(), window)
		f.bothTake(30, -1, nil)
		next := nextRequestAfterLoss(t, f, 2, p)
		t.Logf("window %d: after a loss of session 2 (opened mid-flight, no complete seen): %s", window, fmtTime(next.after))
		if !next.after.IsZero() {
			t.Errorf("window %d: want a full snapshot, got a start %s", window, fmtTime(next.after))
		}
	}
}

func TestFullSnapshotAgain_ResetOfASessionOpenedDuringAFullSnapshotThatItDidNotSee(t *testing.T) {
	for _, window := range []int{statefulWindow, 60, 0} {
		f, _, _ := secondFullFeed(t, defaultSettings(), window)
		before := len(f.out.calls)
		if !f.bothTake(600, 3*time.Minute, func() bool { return len(f.out.calls) > before || f.lagging(2) }) {
			t.Fatalf("window %d: the net did not act", window)
		}
		if f.lagging(2) {
			t.Errorf("window %d: lagging instead of reset", window)
			continue
		}
		preflight, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
		t.Logf("window %d: the net's recovery before the reset: pre %s live %s", window, fmtTime(preflight.after), fmtTime(liveReq.after))
		if !preflight.after.IsZero() {
			t.Errorf("window %d: net's recovery is a start %s, want full", window, fmtTime(preflight.after))
		}
		f.accept(preflight)
		f.accept(liveReq)
		if len(f.resetSessions()) != 1 {
			t.Fatalf("window %d: resets %v", window, f.resetSessions())
		}
		f.resetDone()
		again := f.lastSnapshot(pre)
		t.Logf("window %d: after the reset: pre %s", window, fmtTime(again.after))
		if again.requestID == preflight.requestID {
			t.Fatalf("window %d: not asked again", window)
		}
		if !again.after.IsZero() {
			t.Errorf("window %d: after the reset a start %s, want full", window, fmtTime(again.after))
		}
	}
}

// secondFullInFlight is secondFullFeed with the second full snapshot still in flight: session 2
// opened while it was, and does not wait for it.
func secondFullInFlight(t *testing.T) (*feed, snapshotRequest, snapshotRequest) {
	return secondFullInFlightIn(t, statefulWindow)
}

// secondFullInFlightIn is secondFullInFlight with the producers' stateful window in minutes.
func secondFullInFlightIn(t *testing.T, window int) (*feed, snapshotRequest, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), window)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	f.alive(live)
	p, l := f.lastSnapshot(pre), f.lastSnapshot(live)
	if !p.after.IsZero() || !l.after.IsZero() {
		t.Fatalf("second request not a full snapshot: pre %s live %s", fmtTime(p.after), fmtTime(l.after))
	}
	f.open(2, all)
	return f, p, l
}

// askedAfter runs on until a request of the producer other than first goes out, and returns it.
func askedAfter(t *testing.T, f *feed, p int, first snapshotRequest) snapshotRequest {
	t.Helper()
	for range 400 {
		if r := f.lastSnapshot(p); r.requestID != first.requestID {
			return r
		}
		f.runWithAlives(5 * time.Second)
	}
	t.Fatalf("no request after %d", first.requestID)
	return snapshotRequest{}
}

// The queue of a session that opened while the full snapshot was in flight is lost while it still
// is: the recovery that asks again, once the first has completed for the others, is a full one.
func TestFullSnapshotAgain_LostQueueWhileTheFullSnapshotIsInFlight(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.lost(2)
	f.reopened(2)
	f.complete(p, 1)
	f.complete(l, 1)
	next := askedAfter(t, f, pre, p)
	if !next.after.IsZero() {
		t.Errorf("want a full snapshot, got a start %s", fmtTime(next.after))
	}
	if got, ok := f.resume(pre); !ok || !got.IsZero() {
		t.Errorf("the resume point while the full snapshot is outstanding is %s (ok %v), want the zero time", fmtTime(got), ok)
	}
}

// A session saw the snapshot_complete of a full snapshot and loses its queue before it took
// anything: the replay it had is gone, and so is what the earlier full snapshot gave it.
func TestFullSnapshotAgain_QueueLostAfterTheCompleteBeforeAnyTake(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	f.alive(live)
	second := f.lastSnapshot(pre)
	if !second.after.IsZero() {
		t.Fatalf("second request is not a full snapshot: %s", fmtTime(second.after))
	}
	f.complete(second, 1)
	f.complete(f.lastSnapshot(live), 1)
	f.clock.advance(time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	next := askedAfter(t, f, pre, second)
	if !next.after.IsZero() {
		t.Errorf("want a full snapshot, got a start %s", fmtTime(next.after))
	}
}

// The producer is disabled and enabled again after a full snapshot a session did not see: the
// gap of the enable asks for a full snapshot.
func TestFullSnapshotAgain_EnableGapOfASessionThatMissedTheFullSnapshot(t *testing.T) {
	f, p, l := secondFullFeed(t, defaultSettings(), statefulWindow)
	_ = l
	f.advance(time.Second)
	f.cat.setDisabled(pre, true)
	f.advance(time.Second)
	f.cat.setDisabled(pre, false)
	f.advance(time.Second)
	next := askedAfter(t, f, pre, p)
	if !next.after.IsZero() {
		t.Errorf("want a full snapshot, got a start %s", fmtTime(next.after))
	}
}

// The API refuses or never answers the full snapshot a session must get: asked again, it is a
// full snapshot each time, up to the cap of the failures in a row.
func TestFullSnapshotAgain_FailedRequestsAreAskedAsFullSnapshots(t *testing.T) {
	for _, fail := range []string{"refused", "timed out"} {
		f, p, _ := secondFullInFlight(t)
		f.lost(2)
		f.reopened(2)
		f.complete(p, 1)
		f.complete(f.lastSnapshot(live), 1)
		next := askedAfter(t, f, pre, p)
		for i := range 4 {
			if !next.after.IsZero() {
				t.Fatalf("%s: request %d is a start %s, want a full snapshot", fail, i, fmtTime(next.after))
			}
			if fail == "refused" {
				f.refuse(next)
			} else {
				f.accept(next)
				f.runWithAlives(6 * time.Minute)
			}
			next = askedAfter(t, f, pre, next)
		}
		if !next.after.IsZero() {
			t.Errorf("%s: the last request is a start %s, want a full snapshot", fail, fmtTime(next.after))
		}
	}
}

// A session that discards the recovery (the client had the producer disabled) and one that
// opened while the full snapshot was in flight: the recovery asked again is a full snapshot.
func TestFullSnapshotAgain_DiscardedByASessionThatMissedIt(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.accept(p)
	f.m.recoveryDiscarded(sid(1), pre, p.requestID)
	f.complete(l, 1)
	f.snapshotComplete(1, pre, p.requestID)
	next := askedAfter(t, f, pre, p)
	if !next.after.IsZero() {
		t.Errorf("want a full snapshot, got a start %s", fmtTime(next.after))
	}
}

// Once a full snapshot has completed for every session, nothing keeps it: the next unrelated
// gap asks a timed start.
func TestFullSnapshotAgain_NoTraceOnceNothingIsMissing(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	// session 2 missed the full snapshot: its loss asks one again, and it sees that complete
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	r := askedAfter(t, f, pre, p)
	if !r.after.IsZero() {
		t.Fatalf("setup: the loss of a session that missed the full snapshot asked a start %s", fmtTime(r.after))
	}
	f.complete(r, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.unsubscribed(pre)
	f.clock.advance(5 * time.Second)
	f.alive(pre)
	again := askedAfter(t, f, pre, r)
	if again.after.IsZero() {
		t.Errorf("a gap with nothing missing asked a full snapshot")
	}
	f.complete(again, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	// session 2 has seen the complete of a recovery since: a loss of its queue asks a timed start
	f.clock.advance(time.Second)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	last := askedAfter(t, f, pre, again)
	if last.after.IsZero() {
		t.Errorf("a session that has seen a complete since asked a full snapshot")
	}
}

// A full snapshot in flight is given up while a gap that it covered was joined with a start
// after it (a client's rewind): the rest asks again as a full snapshot only if the recovery is
// given up, and a timed start once it completes.
func TestFullSnapshotAgain_RenumberedGapAsksFullOnlyIfTheRecoveryIsGivenUp(t *testing.T) {
	for _, giveUp := range []bool{false, true} {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(live)
		first := f.lastSnapshot(live)
		f.clock.advance(time.Second)
		f.live(1, live, 0)
		f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
		if giveUp {
			f.lost(1)
			f.reopened(1)
			f.alive(live)
			next := f.lastSnapshot(live)
			if !next.after.IsZero() {
				t.Errorf("given up: want a full snapshot, got %s", fmtTime(next.after))
			}
			continue
		}
		f.complete(first, 1)
		next := f.lastSnapshot(live)
		if next.requestID == first.requestID || next.after.IsZero() {
			t.Errorf("completed: want a timed start after the full snapshot, got %v %s", next.requestID, fmtTime(next.after))
		}
	}
}

// The asked starts keep the full snapshot when they are full, and the earliest and the latest
// timed ones: a middle one goes (TestRound25_TheBoundedStartsKeepTheEarliestAndTheLatest).
func TestFullSnapshotAgain_StartsKeepTheZeroPastTheLimit(t *testing.T) {
	var ss starts
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ss = ss.with(time.Time{})
	for i := range 2 * maxStarts {
		ss = ss.with(base.Add(time.Duration(i) * time.Minute))
	}
	if len(ss) != maxStarts || !ss.fullSnapshot() {
		t.Fatalf("starts %v: want %d with the zero", ss, maxStarts)
	}
	if !ss[1].Equal(base) {
		t.Errorf("earliest timed start %s, want %s", fmtTime(ss[1]), fmtTime(base))
	}
	if want := base.Add(time.Duration(2*maxStarts-1) * time.Minute); !ss[len(ss)-1].Equal(want) {
		t.Errorf("latest start %s, want %s", fmtTime(ss[len(ss)-1]), fmtTime(want))
	}
	var timed starts
	for i := range 2 * maxStarts {
		timed = timed.with(base.Add(time.Duration(i) * time.Minute))
	}
	if timed.fullSnapshot() || len(timed) != maxStarts {
		t.Errorf("timed starts %v", timed)
	}
}

// A gap of the producer, its rewind or a lane carries the full snapshot: the recovery is one,
// and the start of the gap, the resume point, stays.
func TestFullSnapshotAgain_AnyGapThatAsksFullMakesTheRecoveryFull(t *testing.T) {
	for _, where := range []string{"producer", "rewind", "lane"} {
		f := upWith(t, all)
		tr := f.m.byID[pre]
		from := f.now().Add(-time.Minute)
		g := &gap{from: from, asked: starts(nil).with(time.Time{})}
		switch where {
		case "producer":
			tr.gap = g
		case "rewind":
			tr.rewind = g
		case "lane":
			f.m.session(sid(1)).lane(pre).gap = g
		}
		if after, judged := f.m.after(tr, f.m.oldestGap(tr)); !after.IsZero() || !judged.IsZero() {
			t.Errorf("%s: after %s judged %s, want a full snapshot", where, fmtTime(after), fmtTime(judged))
		}
		expectTime(t, f.m.oldestGap(tr), from, where+": the gap's start")
		tr.gap, tr.rewind = nil, nil
		f.m.session(sid(1)).lane(pre).gap = nil
		if after, _ := f.m.after(tr, from); after.IsZero() {
			t.Errorf("%s: no gap asks a full snapshot, got one", where)
		}
	}
}

// lateThroughAFullSnapshot: both sessions are up by the first full snapshots; session 2 takes a
// late delivery (its lane is late); session 1 loses its queue before it took a message, which
// asks a second full snapshot while session 2 is late; both sessions see its complete.
func lateThroughAFullSnapshot(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.live(2, pre, 40*time.Second)
	if l := f.m.session(sid(2)).lane(pre); !l.lateSet {
		t.Fatalf("session 2 is not late")
	}
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	p := f.lastSnapshot(pre)
	if len(f.snapshots(pre)) != 2 || !p.after.IsZero() {
		t.Fatalf("setup: the second request is %d, a start %s", len(f.snapshots(pre)), fmtTime(p.after))
	}
	l := laneOf(f, 2, pre)
	late := l.lateFrom
	if asOf := f.m.byID[pre].active.asOf; late.IsZero() || !late.Before(asOf) {
		t.Fatalf("setup: session 2 is late from %s, want a start before the snapshot's own time %s", fmtTime(late), fmtTime(asOf))
	}
	f.complete(p, 1, 2)
	if !l.lateSet || !l.lateFrom.Equal(late) {
		t.Fatalf("the completed snapshot moved the late start from %s to %s", fmtTime(late), fmtTime(l.lateFrom))
	}
	return f, p
}

// A lane that was late while a full snapshot was in flight, and is on time again: the completion
// settles the zero of the full snapshot that ended over it, and the gap it opens asks a timed
// start. Driven by real deliveries: the lane's late start is set by a late take, the recovery
// completes over it, the lane takes on time again.
func TestFullSnapshotAgain_LateLaneDoesNotKeepTheFullSnapshot(t *testing.T) {
	f, p := lateThroughAFullSnapshot(t)
	s2 := f.m.session(sid(2))
	l := s2.lane(pre)
	late := l.lateFrom
	if point, ok := f.resume(pre); !ok || point.IsZero() || point.After(late) {
		t.Errorf("the resume point is %s (%v), want no later than the late start %s", fmtTime(point), ok, fmtTime(late))
	}
	if l.lateAsked.fullSnapshot() {
		t.Fatalf("the late lane's starts %v still hold the full snapshot that ended over it", l.lateAsked)
	}
	// another late take settles the completion's jump: the lane stays late, and holds no full
	// snapshot any more
	f.advance(time.Second)
	f.live(2, pre, 40*time.Second)
	tr := f.m.byID[pre]
	if len(l.jumps) != 0 || !l.lateSet {
		t.Fatalf("setup: jumps %v, late %v: want a late lane with no jump", l.jumps, l.lateSet)
	}
	if m := f.m; m.heldAsked(tr, s2, l, m.dropStart(s2, l)).fullSnapshot() {
		t.Fatalf("setup: the held starts still hold the zero")
	}
	if f.m.holdsFullSnapshot(tr, s2, l) {
		t.Errorf("a lane late over a completed full snapshot holds it")
	}
	n := len(f.snapshots(pre))
	if !f.bothTake(120, 0, func() bool { return len(f.snapshots(pre)) > n }) {
		t.Fatalf("no request once the lane is on time again")
	}
	if next := f.lastSnapshot(pre); next.requestID == p.requestID || next.after.IsZero() || next.after.After(late) {
		t.Errorf("the request after the late lane is %d, a start %s: want a timed start no later than %s", next.requestID, fmtTime(next.after), fmtTime(late))
	}
}

// The first take after a full snapshot that the session saw complete is late: the lane's late
// start is the checkpoint the snapshot moved it to, and no zero. The snapshot's replay and its
// marker came off the queue before that take, so the queue cannot have dropped any of it, and
// a timed start from the checkpoint gives all the queue may have dropped since. A full snapshot
// here would repeat what the session has (a reset where a timed start suffices).
func TestFullSnapshotAgain_FirstLateTakeAfterACompletedFullSnapshotAsksTimed(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	if !first.after.IsZero() {
		t.Fatalf("setup: the first request is a start %s", fmtTime(first.after))
	}
	l := f.m.session(sid(2)).lane(pre)
	if len(l.jumps) == 0 || !l.jumps[0].asked.fullSnapshot() {
		t.Fatalf("setup: the lane keeps no jump of a full snapshot: %v", l.jumps)
	}
	f.live(2, pre, 40*time.Second)
	if !l.lateSet || l.lateAsked.fullSnapshot() {
		t.Fatalf("late %v, starts %v: want a late lane that asks no zero", l.lateSet, l.lateAsked)
	}
	n := len(f.snapshots(pre))
	if !f.bothTake(120, 0, func() bool { return len(f.snapshots(pre)) > n }) {
		t.Fatalf("no request once the lane is on time again")
	}
	if next := f.lastSnapshot(pre); next.after.IsZero() {
		t.Errorf("the request after the late take is a full snapshot, want a timed start")
	}
}

// A lane whose checkpoint lies far past the window, holding a full snapshot only through the
// completion's jump (no missed snapshot): the net resets it, asks the full snapshot before the
// reset, and the one after is a full snapshot. A jump a recovery that started at the lane's
// checkpoint left holds no full snapshot, so the same lane lags.
func TestFullSnapshotAgain_NetResetsALaneThatHoldsAFullSnapshotThroughAJump(t *testing.T) {
	for _, how := range []string{"jump", "missed", "none"} {
		full := how != "none"
		f, _, _ := secondFullFeed(t, defaultSettings(), 60)
		f.bothTake(10, 0, nil)
		s2 := f.m.session(sid(2))
		l := s2.lane(pre)
		l.missedFull = how == "missed"
		at := time.Time{}
		if how != "jump" {
			at = f.now().Add(-time.Hour)
		}
		l.checkpoint = f.now().Add(-3 * time.Hour)
		// a jump the lane's own takes do not settle
		l.jumps = []jump{{at: f.m.mono() + 24*time.Hour, from: l.checkpoint.Add(-time.Hour), before: l.checkpoint.Add(-time.Hour), asked: starts(nil).with(at)}}
		before := len(f.out.calls)
		f.bothTake(600, 3*time.Minute, func() bool { return len(f.out.calls) > before || f.lagging(2) })
		if f.lagging(2) != !full {
			t.Fatalf("full %v: lagging %v", full, f.lagging(2))
		}
		if !full {
			continue
		}
		net := f.lastSnapshot(pre)
		if !net.after.IsZero() {
			t.Fatalf("the net's recovery is a start %s, want full", fmtTime(net.after))
		}
		f.accept(net)
		f.accept(f.lastSnapshot(live))
		if len(f.resetSessions()) != 1 {
			t.Fatalf("resets %v\n%v", f.resetSessions(), f.logs.take())
		}
		f.resetDone()
		if again := f.lastSnapshot(pre); again.requestID == net.requestID || !again.after.IsZero() {
			t.Errorf("after the reset: %d %s, want a new full snapshot", again.requestID, fmtTime(again.after))
		}
	}
}

// A jump that started a full snapshot is held by a lane whose gap starts after it.
func TestFullSnapshotAgain_HeldStartsOfAJumpCarryTheZero(t *testing.T) {
	f := upWith(t, all)
	l := f.m.session(sid(1)).lane(pre)
	l.jumps = []jump{{at: f.m.mono(), from: f.now().Add(-time.Hour), before: f.now().Add(-time.Hour), asked: starts(nil).with(time.Time{})}}
	if got := f.m.heldAsked(f.m.byID[pre], f.m.session(sid(1)), l, f.now().Add(-time.Minute)); !got.fullSnapshot() {
		t.Errorf("held starts %v, want the full snapshot", got)
	}
}

// A gap a full snapshot in flight covered, joined with another start, asks for it again as a
// full snapshot only once the recovery is given up.
func TestFullSnapshotAgain_RenumberedGapKeepsTheZeroOnlyWhenTheRecoveryIsGivenUp(t *testing.T) {
	f, p, _ := secondFullInFlight(t)
	tr := f.m.byID[pre]
	a := tr.active
	if a == nil || a.requestID != p.requestID {
		t.Fatal("no full snapshot in flight")
	}
	g := &gap{from: f.now(), seq: a.covers}
	tr.rewind = g
	f.m.renumbering(tr, g)
	g.seq = a.covers + 1 // the number a renumbered gap gets
	if g.asked.fullSnapshot() {
		t.Fatalf("the zero is kept while the recovery is in flight")
	}
	f.m.askedAgainFrom(tr, a)
	if !g.asked.fullSnapshot() {
		t.Errorf("the recovery was given up and the zero is not kept: %v", g.asked)
	}
}

func TestFullSnapshotAgain_EarliestFromSkipsTheZero(t *testing.T) {
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ss := starts(nil).with(time.Time{}).with(at)
	if got, ok := ss.earliestFrom(time.Time{}); !ok || !got.Equal(at) {
		t.Errorf("earliest from %s, %v", fmtTime(got), ok)
	}
}

// Two unsubscribed alives before the API accepts the first full snapshot: the producer's gap the
// second renumbers is closed by the snapshot's complete as far as it covered it, and the gap that
// stays asks a timed start; given up, it asks the full snapshot again.
func TestFullSnapshotAgain_UnsubscribedAliveBeforeAcceptanceLeavesNoStaleZero(t *testing.T) {
	for _, givenUp := range []bool{false, true} {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.unsubscribed(pre)
		p := f.lastSnapshot(pre)
		if !p.after.IsZero() {
			t.Fatalf("setup: the first request is a start %s", fmtTime(p.after))
		}
		f.unsubscribed(pre)
		tr := f.m.byID[pre]
		if tr.gap == nil || tr.gap.asked.fullSnapshot() {
			t.Fatalf("given up %v: the renumbered producer gap holds a zero before the snapshot has ended: %+v", givenUp, tr.gap)
		}
		n := len(f.snapshots(pre))
		if givenUp {
			f.lost(1)
			f.reopened(1)
		} else {
			f.complete(p, 1)
		}
		next := askedAfter(t, f, pre, p)
		if len(f.snapshots(pre)) <= n {
			t.Fatalf("given up %v: no request after the end", givenUp)
		}
		if givenUp != next.after.IsZero() {
			t.Errorf("given up %v: the request after is a start %s", givenUp, fmtTime(next.after))
		}
	}
}

// The first full snapshot timed out (its lane's gap asks it again) and its retry is in flight
// when the client sets a timed start: the retry that completes closes the zero it stood for,
// and the rest asks a timed start; the retry given up asks the full snapshot again.
func TestFullSnapshotAgain_RenumberedGapDropsTheZeroOfTheRetryThatCompletes(t *testing.T) {
	for _, giveUp := range []bool{false, true} {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(live)
		first := f.lastSnapshot(live)
		f.accept(first)
		retry := askedAfter(t, f, live, first)
		if !retry.after.IsZero() {
			t.Fatalf("setup: the retry is a start %s", fmtTime(retry.after))
		}
		f.clock.advance(time.Second)
		f.live(1, live, 0)
		f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
		g := f.m.session(sid(1)).lane(live).gap
		if g == nil || g.asked.fullSnapshot() {
			t.Fatalf("the renumbered gap keeps the zero the timeout gave it while the retry is in flight: %+v", g)
		}
		if giveUp {
			f.lost(1)
			f.reopened(1)
			f.alive(live)
		} else {
			f.complete(retry, 1)
		}
		next := askedAfter(t, f, live, retry)
		if giveUp != next.after.IsZero() {
			t.Errorf("given up %v: the request after the retry is a start %s", giveUp, fmtTime(next.after))
		}
	}
}

// A full snapshot asked again for a lane whose gap starts at a time (the session missed an
// earlier full snapshot) and discarded by that session: the gap keeps its start, the resume point
// is never the zero time, and the gap asks the full snapshot again.
func TestFullSnapshotAgain_DiscardedFullRetryKeepsTheGapsStart(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.lost(2)
	f.reopened(2)
	lane := f.m.session(sid(2)).lane(pre)
	from := lane.gap.from
	if from.IsZero() {
		t.Fatalf("setup: the lane's gap starts at the zero time")
	}
	f.complete(p, 1)
	f.complete(l, 1)
	r := askedAfter(t, f, pre, p)
	if !r.after.IsZero() {
		t.Fatalf("setup: the request is a start %s", fmtTime(r.after))
	}
	f.accept(r)
	f.m.recoveryDiscarded(sid(2), pre, r.requestID)
	if lane.gap == nil || !lane.gap.from.Equal(from) {
		t.Fatalf("the gap starts at %+v, want %s", lane.gap, fmtTime(from))
	}
	if !lane.gap.asked.fullSnapshot() {
		t.Errorf("the gap does not ask the full snapshot again: %v", lane.gap.asked)
	}
	point, ok := f.resume(pre)
	if !ok || !point.IsZero() {
		t.Errorf("resume point %s (%v), want the zero time while the full snapshot is owed (the gap starts %s)", fmtTime(point), ok, fmtTime(from))
	}
}
