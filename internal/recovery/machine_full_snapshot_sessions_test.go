package recovery

import (
	"testing"
	"time"
)

// the resume point is never later than the earliest outstanding gap start, and zero only when a
// gap starts at zero itself or a full snapshot is owed for the producer (owesFullSnapshot, the
// predicate of the point, which includes the zero a renumbering deferred); with nothing
// outstanding it is not zero
func checkResume(t *testing.T, f *feed, p int, what string) {
	t.Helper()
	got, ok := f.resume(p)
	tr := f.m.byID[p]
	if !ok {
		for _, s := range f.m.sessions {
			if s.lane(p) != nil {
				t.Fatalf("%s: a session receives producer %d and no resume point was ever published", what, p)
			}
		}
		return
	}
	var earliest time.Time
	first := true
	see := func(g *gap) {
		if g == nil {
			return
		}
		if first || g.from.Before(earliest) {
			earliest, first = g.from, false
		}
	}
	see(tr.gap)
	see(tr.rewind)
	for _, s := range f.m.sessions {
		if l := s.lane(p); l != nil {
			see(l.gap)
		}
	}
	owed := f.m.owesFullSnapshot(tr)
	if owed && !got.IsZero() {
		t.Errorf("%s: a full snapshot is owed, resume point %s is not the zero time", what, fmtTime(got))
	}
	if first {
		if got.IsZero() && !owed && !tr.disabledUnclocked {
			t.Errorf("%s: nothing outstanding, resume point is zero", what)
		}
		return
	}
	if got.IsZero() && !earliest.IsZero() && owed {
		return
	}
	if got.After(earliest) {
		t.Errorf("%s: resume point %s later than the earliest outstanding gap %s", what, fmtTime(got), fmtTime(earliest))
	}
	if got.IsZero() && !earliest.IsZero() {
		t.Errorf("%s: resume point zero while the earliest gap is %s", what, fmtTime(earliest))
	}
}

// initialSnapshot > 0: a cold start is timed, and a session opened while it is in flight is not
// owed a full snapshot.
func TestFullSnapshotAgainSessions_InitialSnapshotColdStartStaysTimed(t *testing.T) {
	s := defaultSettings()
	s.initialSnapshot = 30 * time.Minute
	f := newFeedWith(t, s, statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	p, l := f.lastSnapshot(pre), f.lastSnapshot(live)
	if p.after.IsZero() || l.after.IsZero() {
		t.Fatalf("cold start with initialSnapshot asked full")
	}
	f.open(2, all)
	f.complete(p, 1)
	f.complete(l, 1)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	next := askedAfter(t, f, pre, p)
	if next.after.IsZero() {
		t.Errorf("initialSnapshot>0: loss of session opened mid-flight asked a full snapshot")
	}
	f.complete(next, 1, 2)
	// session 1 loses its queue before a take, after complete: still timed
	f.lost(1)
	f.reopened(1)
	n2 := askedAfter(t, f, pre, next)
	if n2.after.IsZero() {
		t.Errorf("initialSnapshot>0: loss asked a full snapshot")
	}
}

// Three sessions: two open mid-flight of a second full snapshot; each one's loss asks full; once
// all have seen a complete, the next gap is timed.
func TestFullSnapshotAgainSessions_ThreeSessionsMissedFullThenClean(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.open(3, all)
	f.complete(p, 1)
	f.complete(l, 1)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.lost(3)
	f.reopened(3)
	r := askedAfter(t, f, pre, p)
	if !r.after.IsZero() {
		t.Errorf("loss of session 3 (missed full): want full, got %s", fmtTime(r.after))
	}
	checkResume(t, f, pre, "after loss of 3")
	if f.isDown(pre) != true {
		t.Errorf("producer up while a recovery is active")
	}
	f.complete(r, 1, 2, 3)
	f.complete(f.lastSnapshot(live), 1, 2, 3)
	f.clock.advance(time.Second)
	for _, n := range []int{1, 2, 3} {
		f.live(n, pre, 0)
	}
	f.unsubscribed(pre)
	f.clock.advance(5 * time.Second)
	f.alive(pre)
	again := askedAfter(t, f, pre, r)
	if again.after.IsZero() {
		t.Errorf("stale trace: full snapshot asked with nothing missing")
	}
}

// A session that opened mid-flight (missedFull, no gap) next to session 1 whose short loss needs
// only seconds: the producer's recovery is timed, not full.
func TestFullSnapshotAgainSessions_MissedFullLaneWithoutGapDoesNotForceFullOnOthers(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.lost(1)
	f.reopened(1)
	r := askedAfter(t, f, pre, p)
	if r.after.IsZero() {
		t.Errorf("session 1's short loss next to a missedFull lane without gap asked a full snapshot")
	}
}

// A session that missed the full snapshot is not cleared by the complete of a timed recovery it
// saw: its later loss asks a full snapshot, and only that one's complete clears it.
func TestFullSnapshotAgainSessions_MissedFullClearedOnlyByASnapshotCompleteItSaw(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	// session 2 sees the complete of a timed recovery R (session 1's short gap), then loses its queue
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.lost(1)
	f.reopened(1)
	r := askedAfter(t, f, pre, p)
	if r.after.IsZero() {
		t.Fatalf("setup: R is full")
	}
	f.complete(r, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.clock.advance(time.Second)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	n := askedAfter(t, f, pre, r)
	if !n.after.IsZero() {
		t.Fatalf("session 2 missed the full snapshot and saw only a timed complete: its loss asks a start %s, want a full snapshot", fmtTime(n.after))
	}
	// the complete of that full snapshot clears it: the next loss is timed again
	f.complete(n, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.clock.advance(time.Second)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	if last := askedAfter(t, f, pre, n); last.after.IsZero() {
		t.Errorf("stale trace: a session that has seen a full snapshot's complete asked a full snapshot")
	}
}

// An event recovery of the same producer completes for session 2 while it missed the full: it
// must not clear missedFull.
func TestFullSnapshotAgainSessions_EventCompleteDoesNotClearMissedFull(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	f.m.snapshotComplete(sid(2), pre, id, f.stamp())
	f.m.markerSettled(sid(2), pre, id)
	f.m.snapshotComplete(sid(1), pre, id, f.stamp())
	f.m.markerSettled(sid(1), pre, id)
	f.clock.advance(time.Second)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	n := askedAfter(t, f, pre, p)
	if !n.after.IsZero() {
		t.Errorf("event complete cleared missedFull: loss asks %s", fmtTime(n.after))
	}
}

// A snapshot_complete of the OTHER producer must not clear missedFull of this one. Session 2
// opens while the prematch full snapshot is in flight; the live producer is then asked for again
// (after a disable and an enable), and that request awaits session 2, whose marker is consumed.
func TestFullSnapshotAgainSessions_OtherProducersCompleteDoesNotClearMissedFull(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(l, 1) // session 2 opened after it was asked for: not awaited
	f.advance(time.Second)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	l2 := askedAfter(t, f, live, l)
	if !f.m.byID[live].active.awaited[sid(2)] {
		t.Fatalf("setup: the live request does not await session 2")
	}
	f.complete(l2, 1, 2) // session 2 completes the live request: its marker is consumed
	if f.m.byID[live].active != nil {
		t.Fatalf("setup: the live request is still in flight")
	}
	f.complete(p, 1)
	f.clock.advance(time.Second)
	f.live(2, pre, 0)
	f.lost(2)
	f.reopened(2)
	n := askedAfter(t, f, pre, p)
	if !n.after.IsZero() {
		t.Errorf("other producer's complete cleared missedFull: loss asks %s", fmtTime(n.after))
	}
}

// Flip between ticks: producer disabled and enabled while the full is in flight, session 2 opened
// mid-flight; after completion the enable gap asks full, resume stays non-zero, and the
// producer is not up while the recovery is active.
func TestFullSnapshotAgainSessions_DisableEnableWhileFullInFlight(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.advance(time.Second)
	f.cat.setDisabled(pre, true)
	f.advance(time.Second)
	f.cat.setDisabled(pre, false)
	f.advance(time.Second)
	f.complete(p, 1)
	f.complete(l, 1)
	checkResume(t, f, pre, "after flip")
	n := askedAfter(t, f, pre, p)
	if !n.after.IsZero() {
		t.Errorf("enable gap after flip with a missed full asks %s", fmtTime(n.after))
	}
	checkResume(t, f, pre, "n in flight")
	if !f.isDown(pre) {
		t.Errorf("producer up while full recovery active")
	}
	f.complete(n, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.clock.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.unsubscribed(pre)
	f.clock.advance(5 * time.Second)
	f.alive(pre)
	again := askedAfter(t, f, pre, n)
	if again.after.IsZero() {
		t.Errorf("stale trace after flip: full asked")
	}
}

// The producer is disabled for good while session 2's missedFull is set: nothing may loop or
// hold the producer; enabling later asks one full snapshot and then clean.
func TestFullSnapshotAgainSessions_MissedFullProducerDisabledThenEnabledClears(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	f.cat.setDisabled(pre, true)
	f.runWithAlives(2 * time.Hour)
	f.cat.setDisabled(pre, false)
	f.advance(time.Second)
	n := askedAfter(t, f, pre, p)
	if !n.after.IsZero() {
		t.Errorf("enable after long disable asks timed %s though session 2 holds missedFull", fmtTime(n.after))
	}
	f.complete(n, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	if f.m.session(sid(2)).lane(pre).missedFull {
		t.Errorf("missedFull stays after session 2 saw a complete")
	}
}

// A session opened mid-flight is closed and reopened: the fresh lane gets its own flag.
func TestFullSnapshotAgainSessions_ReopenedSessionFlagFollowsTheFlightNow(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	f.close(2)
	f.open(2, all) // nothing in flight now
	if f.m.session(sid(2)).lane(pre).missedFull {
		t.Errorf("a session opened with no full in flight is flagged")
	}
	f.lost(2)
	f.reopened(2)
	n := askedAfter(t, f, pre, p)
	if n.after.IsZero() {
		t.Errorf("fresh session's loss asked full")
	}
}

// A session that opened while the second full snapshot was in flight holds all of it a reset would
// drop, so with a backlog reaching back past a window of an hour the net resets it rather than
// marking it lagging, and the recovery it asks is a full snapshot. A session that opened after the
// complete holds nothing of it: the same backlog lags it.
func TestFullSnapshotAgainSessions_NetDoesNotLagASessionWhoseNextRecoveryIsFull(t *testing.T) {
	for _, missed := range []bool{true, false} {
		f := newFeedWith(t, defaultSettings(), 60)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		f.complete(f.lastSnapshot(pre), 1)
		f.complete(f.lastSnapshot(live), 1)
		n := &netFeed{feed: f}
		n.runFor(70 * time.Minute)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		f.alive(live)
		p, l := f.lastSnapshot(pre), f.lastSnapshot(live)
		if !p.after.IsZero() || !l.after.IsZero() {
			t.Fatalf("second request not a full snapshot: pre %s live %s", fmtTime(p.after), fmtTime(l.after))
		}
		if missed {
			f.open(2, all)
		}
		f.complete(p, 1)
		f.complete(l, 1)
		if !missed {
			f.open(2, all)
		}
		// its backlog reaches back past the window
		for _, id := range []int{pre, live} {
			f.m.session(sid(2)).lane(id).checkpoint = f.now().Add(-3 * time.Hour)
		}
		before := n.calls()
		n.stale(2, 70*time.Minute, 5*time.Minute, func() bool { return f.lagging(2) || n.calls() > before })
		if !missed {
			if !f.lagging(2) {
				t.Fatalf("control: a session that holds no full snapshot should lag (calls %d -> %d)", before, n.calls())
			}
			continue
		}
		if f.lagging(2) {
			t.Fatalf("session 2 marked lagging although the recovery after a reset is a full snapshot")
		}
		net := f.lastSnapshot(pre)
		if net.requestID == p.requestID || !net.after.IsZero() {
			t.Fatalf("the net's recovery %d is a start %s, want a full snapshot", net.requestID, fmtTime(net.after))
		}
		f.accept(net)
		f.accept(f.lastSnapshot(live))
		if got := f.resetSessions(); len(got) != 1 || got[0] != 2 {
			t.Fatalf("resets %v, want session 2 only", got)
		}
		f.resetDone()
		if again := f.lastSnapshot(pre); again.requestID == net.requestID || !again.after.IsZero() {
			t.Errorf("after the reset: %d %s, want a new full snapshot", again.requestID, fmtTime(again.after))
		}
	}
}

// A gap closed by a full that completes leaves no zero on any gap: checked for every gap holder.
func TestFullSnapshotAgainSessions_NoZeroLeftAfterTheFullCompletes(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	tr := f.m.byID[pre]
	if tr.gap != nil && tr.gap.asked.fullSnapshot() || tr.rewind != nil && tr.rewind.asked.fullSnapshot() {
		t.Errorf("zero left on producer gap/rewind")
	}
	for _, s := range f.m.sessions {
		if ln := s.lane(pre); ln != nil && ln.gap != nil && ln.gap.asked.fullSnapshot() {
			t.Errorf("zero left on lane %v", s.id)
		}
	}
}

// Retry cap / cooldown: the full snapshot refused until the cap; each ask stays full.
func TestFullSnapshotAgainSessions_RetryCapKeepsFull(t *testing.T) {
	f, p, _ := secondFullInFlight(t)
	f.lost(2)
	f.reopened(2)
	f.refuse(p)
	last := p
	retries, afterCap := 0, 0
	for i := 0; i < 12; i++ {
		f.runWithAlives(30 * time.Second)
		r := f.lastSnapshot(pre)
		if r.requestID != last.requestID {
			if !r.after.IsZero() {
				t.Fatalf("retry %d asks timed %s", i, fmtTime(r.after))
			}
			f.refuse(r)
			last = r
			retries++
		}
		checkResume(t, f, pre, "retry")
	}
	if retries == 0 {
		t.Fatalf("no retry was made before the cap")
	}
	// every request made while the clock advances is inspected, not only the last one
	advance := func(d time.Duration) {
		before := len(f.snapshots(pre))
		f.runWithAlives(d)
		for _, r := range f.snapshots(pre)[before:] {
			if r.requestID == last.requestID {
				continue
			}
			if f.m.byID[pre].failures > recoveryReissues {
				afterCap++
				if !r.after.IsZero() {
					t.Fatalf("after cap, asks timed %s", fmtTime(r.after))
				}
			}
			f.refuse(r)
			last = r
		}
	}
	advance(10 * time.Minute)
	if f.m.byID[pre].failures <= recoveryReissues {
		t.Fatalf("failures %d: the cap (%d) was not crossed before the checked retries", f.m.byID[pre].failures, recoveryReissues)
	}
	afterCap = 0
	for i := 0; i < 5; i++ {
		advance(5 * time.Minute)
	}
	if afterCap == 0 {
		t.Fatalf("no retry was made after the cap (%d before it)", retries)
	}
	if f.m.byID[pre].failures <= recoveryReissues {
		t.Fatalf("failures %d: the cap (%d) was never reached", f.m.byID[pre].failures, recoveryReissues)
	}
}
