package recovery

import (
	"testing"
	"time"
)

// A snapshot_complete of a request another client asked for ends the time of the replayed
// message before it: the close handles it as the running loop does (i15). Without it the close
// counts the replay as a full second, the live delivery that follows is explained by it, and the
// lane is not genuinely late, as it is for the running machine.
func TestSampleAtClose_ForeignMarkerEndsTheReplaySpanAsInTheRunningLoop(t *testing.T) {
	setup := func() *feed {
		f := newFeedWith(t, defaultSettings(), 60)
		f.open(1, all)
		f.startFeed()
		f.bothUp(1)
		f.runWithAlives(30 * time.Second)
		return f
	}
	sequence := func(f *feed) []fact {
		replay := factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp(), requestID: 777}
		f.clock.advance(100 * time.Millisecond)
		marker := factForeignMarker{session: sid(1), taken: f.stamp()}
		f.clock.advance(1500 * time.Millisecond)
		// 500 ms over the limit: genuine when the replay counts 100 ms, not when it counts a second
		late := factProcessed{gen: f.gen(1), session: sid(1), producer: live,
			generatedAt: f.now().Add(-(defaultSettings().maxInactivity + 500*time.Millisecond)), taken: f.stamp()}
		return []fact{replay, marker, late}
	}
	run, closing := setup(), setup()
	for _, d := range sequence(run) {
		switch d := d.(type) {
		case factForeignMarker:
			run.m.foreignMarker(d.session, d.taken)
		default:
			runningHandles(run, d)
		}
	}
	closing.m.beginClosing()
	for _, d := range sequence(closing) {
		closing.m.sampleAtClose(d)
	}
	rl, cl := laneOf(run, 1, live), laneOf(closing, 1, live)
	if !rl.lateSet || !rl.genuine {
		t.Fatalf("setup: the running machine's lane is not genuinely late: %+v", rl)
	}
	if cl.lateSet != rl.lateSet || cl.genuine != rl.genuine {
		t.Fatalf("close: lateSet %v genuine %v, running: lateSet %v genuine %v", cl.lateSet, cl.genuine, rl.lateSet, rl.genuine)
	}
}

// i2/i12: two stale samples spanning the stale window make the running net request the
// recoveries it resets after (a full snapshot for a lane that missed one); a fresh sample queued
// after them clears the lane's stale mark. The close refuses the reset, but remembers that it
// would have made it, so the point stays the zero time.
func TestSettledClose_FreshSampleAfterTwoStaleOnesDoesNotTakeBackTheResetTheNetWouldHaveMade(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "the net may reset", true: "another producer of the session cannot be asked: no reset"}[blocked], func(t *testing.T) {
			freshSampleAfterTwoStaleOnes(t, blocked)
		})
	}
}

// blocked: a producer the session receives is waiting for an alive, so the net could not have reset
// the session: the close keeps the timed point, as the running net waits.
func freshSampleAfterTwoStaleOnes(t *testing.T, blocked bool) {
	setup := func() (*feed, *lane) {
		f, ln := missedFullQuiet(t)
		if blocked {
			f.m.byID[live].awaitsAlive = true
		}
		f.m.settings.staleLimit = 12 * time.Second
		f.m.settings.staleWindow = time.Second
		return f, ln
	}
	sequence := func(f *feed) []fact {
		deliver := func(age time.Duration) fact {
			return factProcessed{gen: f.gen(2), session: sid(2), producer: pre, generatedAt: f.now().Add(-age), taken: f.stamp()}
		}
		// the first two are over the stale limit and under the inactivity limit, more than the
		// window apart; the third is fresh
		first := deliver(15 * time.Second)
		f.clock.advance(2 * time.Second)
		second := deliver(15 * time.Second)
		f.clock.advance(time.Second)
		return []fact{first, second, deliver(0)}
	}

	// the running control: the net reaches its reset at the second sample and asks a full snapshot
	control, _ := setup()
	for _, d := range sequence(control) {
		runningHandles(control, d)
	}
	if blocked {
		if control.m.session(sid(2)).pending != nil {
			t.Fatal("setup: the running net started a reset with a producer that cannot be asked")
		}
	} else {
		if control.m.session(sid(2)).pending == nil {
			t.Fatal("setup: the running net did not start a reset")
		}
		if a := control.m.byID[pre].active; a == nil || !a.after.IsZero() {
			t.Fatalf("setup: the running machine asks %+v, want a full snapshot", a)
		}
	}

	f, ln := setup()
	f.m.beginClosing()
	for _, d := range sequence(f) {
		f.m.sampleAtClose(d)
	}
	if ln.above {
		t.Fatal("setup: the fresh sample did not clear the lane's stale mark")
	}
	if p := f.m.session(sid(2)).pending; p != nil || f.m.byID[pre].active != nil {
		t.Fatalf("the closing machine started the reset the running net starts: pending %v, active %v", p, f.m.byID[pre].active)
	}
	if got := f.m.session(sid(2)).wouldReset; got == blocked {
		t.Fatalf("wouldReset is %v, want %v", got, !blocked)
	}
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point published")
	}
	if blocked {
		if point.IsZero() {
			t.Fatal("the point is the zero time, want a timed point: the net could not have reset")
		}
		return
	}
	wantZeroAndFullRestart(t, point)
}

// heldLateOverAbandonedFull is session 2 holding a late alive of the live producer while the
// first full snapshot is in flight; it receives the snapshot_complete (not settled through it);
// session 1 loses its queue before its own marker, so the recovery is given up and session 1
// closes before the retry. The held alive is no late start yet.
func heldLateOverAbandonedFull(t *testing.T) (*feed, *lane) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	l := f.lastSnapshot(live)
	if !l.after.IsZero() || f.inFlight(live) == 0 {
		t.Fatalf("setup: no full snapshot in flight (%s)", fmtTime(l.after))
	}
	f.advance(time.Second)
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(2), f.gen(2), live, at, at, f.stamp(), true, true)
	ln := f.m.session(sid(2)).lane(live)
	if len(ln.held) != 1 || ln.lateSet {
		t.Fatalf("setup: the late alive is not held: %+v", ln)
	}
	f.advance(time.Millisecond)
	f.accept(l)
	f.snapshotCompleteReceived(2, live, l.requestID)
	f.lost(1)
	if f.inFlight(live) != 0 {
		t.Fatal("setup: the full snapshot is still in flight, want it given up")
	}
	f.close(1)
	return f, ln
}

// i3 in the running machine (a guard: it holds on the previous head too): the machine asks the
// retry of the abandoned full snapshot itself, and the held alive that is judged while the retry
// is in flight keeps its zero, so the running machine is not defective here; only the close, which
// comes before the retry, loses it (the test below).
func TestLateOverRecovery_HeldLateAliveOverAnAbandonedFullSnapshotKeepsTheZero(t *testing.T) {
	f, ln := heldLateOverAbandonedFull(t)
	f.advance(time.Second)
	// the session takes a delivery after the alive and settles: the held alive is judged
	f.live(2, live, 0)
	f.markerSettled(2, live, f.lastSnapshot(live).requestID)
	if !ln.lateSet || len(ln.held) != 0 {
		t.Fatalf("setup: the held alive was not judged: %+v", ln)
	}
	if !ln.lateAsked.fullSnapshot() {
		t.Fatalf("the late start keeps %v, want the zero of the full snapshot that was given up", ln.lateAsked)
	}
}

// i3 at the close: the held alive is judged by the settle, and the point stays the zero time.
func TestSettledClose_HeldLateAliveOverAnAbandonedFullSnapshotOwesTheZero(t *testing.T) {
	f, ln := heldLateOverAbandonedFull(t)
	f.m.beginClosing()
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	if !ln.lateSet || !ln.lateAsked.fullSnapshot() {
		t.Fatalf("the settle left lateSet %v lateAsked %v, want a late start that keeps the zero", ln.lateSet, ln.lateAsked)
	}
	point, ok := f.out.lastPoint(live)
	if !ok || !point.IsZero() {
		t.Fatalf("the point is %s (%v), want the zero time", fmtTime(point), ok)
	}
}
