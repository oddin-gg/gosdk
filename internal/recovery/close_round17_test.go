package recovery

import (
	"testing"
	"time"
)

// secondFullHeldByLaterAlive is two recovered sessions with a checkpoint each; session 1 loses
// its queue, which asks a second full snapshot; session 2 takes a late alive of the live
// producer while it is in flight (aliveAt, with the take stamp), receives the marker (not settled
// through it), and session 1 loses its queue again before its own marker and closes: the full
// snapshot is given up. The queued alive is handled by the caller.
func secondFullAbandoned(t *testing.T, marker bool) (f *feed, aliveAt time.Time, taken Stamp) {
	t.Helper()
	f, aliveAt, taken, _ = secondFullAbandonedFrom(t, marker)
	return f, aliveAt, taken
}

// secondFullAbandonedFrom is secondFullAbandoned, and the checkpoint session 2's lane of the live
// producer had at its last take, which the clock has left behind by the time the second recovery
// is requested.
func secondFullAbandonedFrom(t *testing.T, marker bool) (f *feed, aliveAt time.Time, taken Stamp, checkpoint time.Time) {
	t.Helper()
	f = newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.sessionAlive(2, live)
	checkpoint = f.m.session(sid(2)).lane(live).checkpoint
	if checkpoint.IsZero() {
		t.Fatal("setup: the lane of session 2 has no checkpoint")
	}
	f.advance(5 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	f.alive(live)
	l := f.lastSnapshot(live)
	if !l.after.IsZero() || f.inFlight(live) == 0 {
		t.Fatalf("setup: no second full snapshot in flight (%s)", fmtTime(l.after))
	}
	if !checkpoint.Before(f.now()) {
		t.Fatalf("setup: the checkpoint %s is not before the second request's time %s", fmtTime(checkpoint), fmtTime(f.now()))
	}
	f.advance(time.Second)
	aliveAt = f.now().Add(-25 * time.Second)
	taken = f.stamp()
	f.advance(time.Millisecond)
	f.accept(l)
	if marker {
		f.snapshotCompleteReceived(2, live, l.requestID)
	}
	f.lost(1)
	f.close(1)
	if f.inFlight(live) != 0 {
		t.Fatal("setup: the full snapshot is still in flight, want it given up")
	}
	return f, aliveAt, taken, checkpoint
}

// i1: session 2 holds a late alive taken while the second full snapshot was in flight, the
// snapshot is given up, and session 2 loses its own queue before the alive is judged. The gap the
// loss opens asks the full snapshot the abandoned recovery asked for, as it does when the alive
// is judged first.
func TestLoseLane_HeldLateAliveOverAnAbandonedFullSnapshotKeepsTheZeroInTheGap(t *testing.T) {
	f, at, taken := secondFullAbandoned(t, true)
	// the alive was handled while the recovery was in flight: held, not judged
	f.m.sessionAlive(sid(2), f.gen(2), live, at, at, taken, true, true)
	ln := f.m.session(sid(2)).lane(live)
	if len(ln.held) != 1 {
		t.Fatalf("setup: the late alive is not held: %+v", ln)
	}
	f.lost(2)
	if ln.gap == nil || !ln.gap.asked.fullSnapshot() {
		t.Fatalf("the gap of the loss asks %+v, want the zero of the full snapshot that was given up", ln.gap)
	}
}

// i6: the late alive is still queued (taken before the recovery ended, handled after) when the
// session's marker, session 1's loss and its closure are handled: the recovery is abandoned
// before the alive is handled. The alive is held, and judged by the delivery after it, and the
// late start keeps the zero as if it had been handled first.
func TestLateOverRecovery_QueuedAliveHandledAfterTheFullSnapshotWasAbandonedKeepsTheZero(t *testing.T) {
	f, at, taken := secondFullAbandoned(t, true)
	f.m.sessionAlive(sid(2), f.gen(2), live, at, at, taken, true, true)
	ln := f.m.session(sid(2)).lane(live)
	if len(ln.held) != 1 {
		t.Fatalf("setup: the late alive is not held: %+v", ln)
	}
	f.advance(time.Second)
	f.live(2, live, 0)
	f.markerSettled(2, live, f.lastSnapshot(live).requestID)
	if !ln.lateSet || len(ln.held) != 0 {
		t.Fatalf("setup: the held alive was not judged: %+v", ln)
	}
	if !ln.lateAsked.fullSnapshot() {
		t.Fatalf("the late start keeps %v, want the zero of the full snapshot that was given up", ln.lateAsked)
	}
	// the delivery after the jump settled it: the zero is not kept for good
	if len(ln.jumps) != 0 {
		t.Fatalf("the lane keeps the jumps %+v after it took a delivery past them", ln.jumps)
	}
}

// i2/i12: two recovered sessions; session 1 loses its queue before it took a message, which asks
// a second full snapshot; session 2 took a delivery of each producer before it completed, so its
// lanes hold the full snapshot through the completion's jump until they take something after it.
func laneHoldingAFullSnapshotThroughAJump(t *testing.T) *feed {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	f.alive(live)
	p, l := f.lastSnapshot(pre), f.lastSnapshot(live)
	if !p.after.IsZero() || !l.after.IsZero() {
		t.Fatalf("setup: the second request is not a full snapshot: pre %s live %s", fmtTime(p.after), fmtTime(l.after))
	}
	f.live(2, pre, 0)
	f.live(2, live, 0)
	f.advance(time.Second)
	f.complete(p, 1, 2)
	f.complete(l, 1, 2)
	ln := laneOf(f, 2, live)
	if len(ln.jumps) == 0 || ln.missedFull || !ln.jumps[len(ln.jumps)-1].asked.fullSnapshot() {
		t.Fatalf("setup: the lane holds no full snapshot through a jump: %+v", ln)
	}
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.m.settings.staleLimit = 12 * time.Second
	f.m.settings.staleWindow = time.Second
	return f
}

// i2/i12: stale samples of one producer of session 2 make the net reach its reset while the lane
// of the other producer holds a full snapshot through a jump; a fresh delivery of that producer
// retires the jump before the close settles. The running net copies the zero into the reset's
// gap, so the close publishes the zero for that producer, as the control asks a full snapshot.
func TestSettledClose_ResetTheNetWouldHaveMadeKeepsTheZeroOfAJumpThatLaterSettles(t *testing.T) {
	sequence := func(f *feed) []fact {
		deliver := func(p int, age time.Duration) fact {
			return factProcessed{gen: f.gen(2), session: sid(2), producer: p, generatedAt: f.now().Add(-age), taken: f.stamp()}
		}
		first := deliver(pre, 15*time.Second)
		f.clock.advance(2 * time.Second)
		second := deliver(pre, 15*time.Second)
		f.clock.advance(time.Second)
		fresh := deliver(live, 0)
		// the net meets the reset conditions again after the jump is gone: the decision it noted
		// first stands
		f.clock.advance(time.Second)
		return []fact{first, second, fresh, deliver(pre, 15*time.Second), deliver(pre, 15*time.Second)}
	}
	control := laneHoldingAFullSnapshotThroughAJump(t)
	for _, d := range sequence(control) {
		runningHandles(control, d)
	}
	if control.m.session(sid(2)).pending == nil {
		t.Fatal("setup: the running net did not start a reset")
	}
	if a := control.m.byID[live].active; a == nil || !a.after.IsZero() {
		t.Fatalf("setup: the running machine asks %+v of the producer whose lane holds the jump, want a full snapshot", a)
	}

	f := laneHoldingAFullSnapshotThroughAJump(t)
	f.m.beginClosing()
	for _, d := range sequence(f) {
		f.m.sampleAtClose(d)
	}
	if n := len(laneOf(f, 2, live).jumps); n != 0 {
		t.Fatalf("setup: the fresh delivery left %d jumps", n)
	}
	if !f.m.session(sid(2)).wouldReset {
		t.Fatal("setup: the close did not note the reset the net would have made")
	}
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(live)
	if !ok || !point.IsZero() {
		t.Fatalf("the point of the producer is %s (%v), want the zero time", fmtTime(point), ok)
	}
}

// i8: the producer's checkpoint of session 2 is old, still inside the window but before the
// reserve a reset needs, and the other producer's lane of the session missed a full snapshot.
// Two queued deliveries of the old producer, stale by the net's limit and a window apart, move the
// checkpoint as the running handler does, so the net reaches its reset at the second; the close
// handles them with the same state, not with a checkpoint left behind, which would refuse the
// reset on the window and let the point of the other producer stay timed.
func TestSettledClose_QueuedDeliveriesMoveTheCheckpointTheNetsWindowCheckReads(t *testing.T) {
	setup := func() (*feed, []fact) {
		f, p, l := secondFullInFlightIn(t, 60)
		f.complete(p, 1)
		f.complete(l, 1)
		f.advance(10 * time.Second)
		f.alive(pre)
		f.alive(live)
		if !laneOf(f, 2, pre).missedFull {
			t.Fatal("setup: the lane of the other producer did not miss the full snapshot")
		}
		f.m.settings.staleLimit = 12 * time.Second
		f.m.settings.staleWindow = time.Second
		// the old producer's lane holds no full snapshot, which would let the net reset it at any age
		laneOf(f, 2, live).missedFull = false
		laneOf(f, 2, live).checkpoint = f.now().Add(-50 * time.Minute)
		deliver := func() fact {
			return factProcessed{gen: f.gen(2), session: sid(2), producer: live, generatedAt: f.now().Add(-15 * time.Second), taken: f.stamp()}
		}
		first := deliver()
		f.clock.advance(2 * time.Second)
		second := deliver()
		f.clock.advance(time.Second)
		return f, []fact{first, second, factProcessed{gen: f.gen(2), session: sid(2), producer: live, generatedAt: f.now(), taken: f.stamp()}}
	}
	control, facts := setup()
	for _, d := range facts {
		runningHandles(control, d)
	}
	if control.m.session(sid(2)).pending == nil {
		t.Fatal("setup: the running net did not start a reset")
	}
	f, facts := setup()
	f.m.beginClosing()
	// the point of the producer with the old checkpoint, published before the deliveries are handled
	f.m.publishResumePoints()
	before, ok := f.out.lastPoint(live)
	if !ok {
		t.Fatal("setup: no point of the old producer is published before the deliveries")
	}
	checkpoint := laneOf(f, 2, live).checkpoint
	for _, d := range facts {
		f.m.sampleAtClose(d)
	}
	if !laneOf(f, 2, live).checkpoint.After(checkpoint) {
		t.Fatalf("the checkpoint is %s, want it moved past %s by the deliveries", fmtTime(laneOf(f, 2, live).checkpoint), fmtTime(checkpoint))
	}
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point published")
	}
	wantZeroAndFullRestart(t, point)
	// the published point never moves later while the feed closes: it stays where it was, though
	// the checkpoint behind it advanced
	if after, _ := f.out.lastPoint(live); !after.Equal(before) {
		t.Fatalf("the published point of the old producer is %s, want exactly %s", fmtTime(after), fmtTime(before))
	}
	for _, p := range []int{pre, live} {
		points := f.out.pointsOf(p)
		for i := 1; i < len(points); i++ {
			if points[i].After(points[i-1]) {
				t.Fatalf("the point of %d moved later during the close: %s after %s", p, fmtTime(points[i]), fmtTime(points[i-1]))
			}
		}
	}
}

// i16: a full snapshot is asked for session 2's timed lane gap (session 2 missed the earlier full
// snapshot); session 2, the gap's owner, closes; the request is refused; and session 1's discard of
// it is reported after it ended. The gap that discard leaves for session 1 keeps the boundary of
// the timed gap the request stood for, asks the zero, and the request after it is a full
// snapshot (the remembered recovery carries the boundary, retryRange.from).
func TestFullSnapshotAgain_DiscardAfterTheEndKeepsTheTimedBoundaryOfTheGapThatForcedTheFullSnapshot(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.lost(2)
	f.reopened(2)
	from := laneOf(f, 2, pre).gap.from
	if from.IsZero() {
		t.Fatal("setup: the gap of session 2 starts at the zero time")
	}
	f.complete(p, 1)
	f.complete(l, 1)
	r := askedAfter(t, f, pre, p)
	if !r.after.IsZero() {
		t.Fatalf("setup: the request is a start %s", fmtTime(r.after))
	}
	f.close(2)
	f.refuse(r)
	if t.Failed() || f.m.byID[pre].active != nil && f.m.byID[pre].active.requestID == r.requestID {
		t.Fatal("setup: the request is still in flight")
	}
	ended := f.m.byID[pre].ended
	if len(ended) == 0 || ended[0].requestID != r.requestID || !ended[0].undelivered[sid(1)] {
		t.Fatalf("setup: the request is not remembered as undelivered to session 1: %+v", ended)
	}
	f.m.recoveryDiscarded(sid(1), pre, r.requestID)
	g := laneOf(f, 1, pre).gap
	if g == nil || !g.from.Equal(from) {
		t.Fatalf("the gap of session 1 is %+v, want it from the timed boundary %s", g, fmtTime(from))
	}
	if !g.asked.fullSnapshot() {
		t.Fatalf("the gap asks %v, want the zero of the full snapshot", g.asked)
	}
	if next := askedAfter(t, f, pre, r); !next.after.IsZero() {
		t.Fatalf("the request after is a start %s, want a full snapshot", fmtTime(next.after))
	}
}

// A recovery that ends without completing leaves a jump only for the lanes that saw its marker:
// the others are covered by what the recovery remembers it did not deliver. The jump keeps the
// start asked and does not move the checkpoint.
func TestEnded_JumpOnlyForTheLanesThatSawTheMarker(t *testing.T) {
	for _, marker := range []bool{true, false} {
		f, _, _, original := secondFullAbandonedFrom(t, marker)
		ln := laneOf(f, 2, live)
		if !marker {
			if len(ln.jumps) != 0 {
				t.Errorf("a lane that saw no marker keeps the jumps %+v", ln.jumps)
			}
			continue
		}
		// the second recovery was asked after the lane's last take (the setup): a checkpoint
		// advanced as a completion advances it would be the request's time, not the original
		if !ln.checkpoint.Equal(original) {
			t.Errorf("the checkpoint is %s after the abandonment, want the original %s", fmtTime(ln.checkpoint), fmtTime(original))
		}
		if len(ln.jumps) != 1 || !ln.jumps[0].asked.fullSnapshot() || !ln.jumps[0].from.Equal(original) {
			t.Errorf("the lane that saw the marker keeps %+v, want one jump asking the zero from the original checkpoint %s", ln.jumps, fmtTime(original))
		}
	}
}

// The jump of an unfinished recovery says, as a completion's does, whether the recovery asked from
// after the gap it covered began (the window clamped it).
func TestEnded_JumpKeepsWhetherTheRecoveryWasClamped(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	for range 540 {
		f.advance(10 * time.Second)
		f.alive(pre)
		f.alive(live)
		f.sessionAlive(1, pre)
		f.m.sessionAlive(sid(1), f.gen(1), live, f.now(), f.now(), f.stamp(), false, false)
	}
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	clamped := f.lastSnapshot(live)
	l := laneOf(f, 1, live)
	if l.gap == nil || !clamped.after.After(l.gap.from) {
		t.Fatal("setup: the recovery of the loss is not clamped to the window")
	}
	f.accept(clamped)
	f.snapshotCompleteReceived(1, live, clamped.requestID)
	// the session never settles through its marker: the recovery times out
	for range 40 {
		f.advance(10 * time.Second)
		f.m.tick()
	}
	if a := f.m.byID[live].active; a != nil && a.requestID == clamped.requestID || len(l.jumps) != 1 {
		t.Fatalf("setup: the recovery is still in flight, or the lane's jumps are %+v", l.jumps)
	}
	if j := l.jumps[0]; !j.clamped || len(j.asked) != 1 || !j.asked[0].Equal(clamped.after) {
		t.Fatalf("the jump is %+v, want a clamped one that keeps the start %s", j, fmtTime(clamped.after))
	}
}
