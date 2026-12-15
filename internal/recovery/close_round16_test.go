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

// i11: after a clamped completion the first delivery is late and queued when the close comes. A
// client that restarts from the published point, with the same window and the clock where the
// closing machine's was, asks its first recovery no later than the running machine asks the
// delay recovery of the lane after it catches up: the window's margin is not applied twice.
func TestSampleAtClose_RestartFromTheClampedPointAsksNoLaterThanTheRunningMachine(t *testing.T) {
	for _, alive := range []bool{false, true} {
		name := map[bool]string{false: "message", true: "alive"}[alive]
		t.Run(name, func(t *testing.T) {
			deliver := func(f *feed) fact {
				at, taken := f.now().Add(-25*time.Second), f.stamp()
				if alive {
					return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: at, taken: taken, subscribed: true}
				}
				return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: at, taken: taken}
			}
			// the running control: the delivery, then the lane on time, and the delay recovery
			running, clamped, _ := clampedAfterALoss(t)
			runningHandles(running, deliver(running))
			running.clock.advance(time.Millisecond)
			running.live(1, live, 0)
			running.advance(10 * time.Millisecond)
			again := running.lastSnapshot(live)
			if again.requestID == clamped.requestID || again.after.IsZero() {
				t.Fatalf("setup: the running machine's delay recovery is %+v", again)
			}

			f, _, _ := clampedAfterALoss(t)
			// the running machine has published the point, outside the window by now
			f.m.publishResumePoints()
			f.m.beginClosing()
			f.m.sampleAtClose(deliver(f))
			f.m.quietLanesAtClose()
			f.m.settleAtClose()
			f.m.publishResumePoints()
			point, ok := f.out.lastPoint(live)
			if !ok {
				t.Fatal("no point published")
			}

			restart := newFeedWith(t, defaultSettings(), 60)
			restart.clock.advance(f.now().Sub(restart.now()))
			restart.cat.from[live] = point
			restart.open(1, all)
			restart.startFeed()
			restart.alive(pre)
			restart.alive(live)
			first := restart.lastSnapshot(live)
			if first.after.After(again.after) {
				t.Fatalf("the restart from %s asks from %s, later than the running machine's %s",
					fmtTime(point), fmtTime(first.after), fmtTime(again.after))
			}
		})
	}
}

// The point the running machine published is older than the recovery window already (a gap whose
// clamped recovery is still in flight when the close comes): the close replaces it with the start
// the recovery asks from, whichever way that goes, and a restart asks no later than the recovery.
func TestClose_PublishedPointBeforeTheWindowIsReplacedByTheClampedStart(t *testing.T) {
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
	if g := laneOf(f, 1, live).gap; g == nil || !clamped.after.After(g.from) || f.inFlight(live) == 0 {
		t.Fatalf("setup: the recovery %s is not a clamped one in flight over the gap %+v", fmtTime(clamped.after), g)
	}
	f.advance(10 * time.Second)
	published, ok := f.resume(live)
	if !ok || !f.m.beforeWindow(f.m.byID[live], published) {
		t.Fatalf("setup: the published point %s (%v) is not before the window", fmtTime(published), ok)
	}
	f.m.beginClosing()
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	point, _ := f.out.lastPoint(live)
	if !point.After(published) {
		t.Fatalf("the point is %s, want the start the recovery asks from, after %s", fmtTime(point), fmtTime(published))
	}
	restart := newFeedWith(t, defaultSettings(), 60)
	restart.clock.advance(f.now().Sub(restart.now()))
	restart.cat.from[live] = point
	restart.open(1, all)
	restart.startFeed()
	restart.alive(pre)
	restart.alive(live)
	if first := restart.lastSnapshot(live); first.after.After(clamped.after) {
		t.Fatalf("the restart asks from %s, later than the recovery in flight's %s", fmtTime(first.after), fmtTime(clamped.after))
	}
}

// pointInWindow leaves the zero time, a point inside the window and a point of a producer with no
// window as they are, whatever starts the late lanes keep.
func TestPointInWindow_LeavesWhatTheWindowDoesNotClamp(t *testing.T) {
	f, _, l := clampedAfterALoss(t)
	tr := f.m.byID[live]
	l.lateSet, l.lateFrom = true, f.now().Add(-2*time.Hour)
	low, _ := f.m.windowLow(tr)
	l.lateAsked = starts{low.Add(time.Second)}
	inside := low.Add(time.Minute)
	if got := f.m.pointInWindow(tr, inside); !got.Equal(inside) {
		t.Fatalf("a point inside the window is %s, want %s", fmtTime(got), fmtTime(inside))
	}
	if got := f.m.pointInWindow(tr, time.Time{}); !got.IsZero() {
		t.Fatalf("the zero time is %s", fmtTime(got))
	}
	if got := f.m.pointInWindow(tr, l.lateFrom); !got.Equal(low.Add(time.Second)) {
		t.Fatalf("a point before the window is %s, want the late lane's start in the window %s", fmtTime(got), fmtTime(low.Add(time.Second)))
	}
}

// The recovery in flight counts when it asked from inside the window; a full snapshot (the zero
// time) and one that asked from before the window do not lower the clamped start.
func TestPointInWindow_RecoveryInFlightCountsOnlyWhenItAskedFromInsideTheWindow(t *testing.T) {
	f, _, _ := clampedAfterALoss(t)
	tr := f.m.byID[live]
	low, _ := f.m.windowLow(tr)
	old := low.Add(-time.Hour)
	clamped, _ := f.m.after(tr, old)
	for _, c := range []struct {
		name  string
		after time.Time
		want  time.Time
	}{
		{"inside the window", low.Add(5 * time.Second), low.Add(5 * time.Second)},
		{"a full snapshot", time.Time{}, clamped},
		{"before the window", low.Add(-time.Minute), clamped},
	} {
		tr.active = &active{requestID: 1, after: c.after}
		if got := f.m.pointInWindow(tr, old); !got.Equal(c.want) {
			t.Errorf("%s: %s, want %s", c.name, fmtTime(got), fmtTime(c.want))
		}
	}
	tr.active = nil
}
