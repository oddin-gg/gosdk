package recovery

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// The resume point at the close is decided over the settled state: the actor handles every fact
// it was given, judges every late alive a lane holds (machine.settleAtClose), and only then does
// owesFullSnapshot add what the machine, left running, could still come to ask. These tests are
// that step at the machine, one scenario for each term of the predicate and for the startup case
// that keeps the timed point.

// closeSettled is the close as the actor does it for a machine whose facts are all handled: the
// enable epochs read, the quiet lanes looked at, the held late alives judged, the point
// published, and the sessions closed. It returns the point published for pre; it must exist.
func closeSettled(t *testing.T, f *feed, sessions ...int) time.Time {
	t.Helper()
	f.m.beginClosing()
	f.m.reconcileEnabling()
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	for _, n := range sessions {
		f.close(n)
	}
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point published")
	}
	// the point never moves later while the feed closes
	points := f.out.pointsOf(pre)
	for i := 1; i < len(points); i++ {
		if points[i].After(points[i-1]) {
			t.Fatalf("the point moved later during the close: %s after %s", fmtTime(points[i]), fmtTime(points[i-1]))
		}
	}
	return point
}

// wantZeroAndFullRestart checks the point is the zero time and a restart from it asks a full
// snapshot.
func wantZeroAndFullRestart(t *testing.T, point time.Time) {
	t.Helper()
	if !point.IsZero() {
		t.Errorf("the point is %s, want the zero time", fmtTime(point))
	}
	if first := restartFirstRequest(t, point); !first.after.IsZero() {
		t.Errorf("the restart asks %s, want a full snapshot", fmtTime(first.after))
	}
}

// missedFullQuiet is session 2 opened during a second full snapshot of the producer, which then
// completed for session 1 only: session 2's lane has missedFull and nothing else, and both
// sessions take messages.
func missedFullQuiet(t *testing.T) (*feed, *lane) {
	t.Helper()
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	ln := f.m.session(sid(2)).lane(pre)
	if !ln.missedFull || ln.gap != nil || ln.late || ln.lateSet || len(ln.held) > 0 || ln.disabledSet || ln.above {
		t.Fatalf("setup: lane %+v is not a quiet lane that missed a full snapshot", ln)
	}
	if tr := f.m.byID[pre]; tr.active != nil || f.m.asksFullSnapshot(tr) {
		t.Fatal("setup: a full snapshot is in flight or asked")
	}
	return f, ln
}

// Each state of a lane that missed a full snapshot from which the machine could still ask one
// holds the zero point by itself: the request predicate does not ask yet.
func TestSettledClose_MissedFullLaneThatCouldStillOpenAGapIsTheZeroPoint(t *testing.T) {
	cases := []struct {
		name string
		do   func(f *feed, ln *lane)
		is   func(ln *lane) bool
	}{
		{"late flag", func(f *feed, ln *lane) {
			// older than the limit, younger than the stale limit: the delay check says late
			// before a delivery proves a start
			at := f.now().Add(-40 * time.Second)
			f.m.sample(f.m.session(sid(2)), ln, f.m.byID[pre], at, f.stamp())
			f.advance(time.Second)
		}, func(ln *lane) bool { return ln.late && !ln.lateSet }},
		{"late start", func(f *feed, ln *lane) { f.live(2, pre, 40*time.Second) },
			func(ln *lane) bool { return ln.lateSet }},
		{"late alive held", func(f *feed, ln *lane) {
			at := f.now().Add(-time.Minute)
			f.m.sessionAlive(sid(2), f.gen(2), pre, at, at, f.stamp(), true, true)
		}, func(ln *lane) bool { return len(ln.held) == 1 && !ln.lateSet }},
		{"producer disabled", func(f *feed, ln *lane) {
			f.cat.setDisabled(pre, true)
			f.advance(time.Second)
		}, func(ln *lane) bool { return ln.disabledSet }},
		{"above the stale limit", func(f *feed, ln *lane) {
			at := f.now().Add(-3 * time.Minute)
			f.m.sample(f.m.session(sid(2)), ln, f.m.byID[pre], at, f.stamp())
		}, func(ln *lane) bool { return ln.above }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, ln := missedFullQuiet(t)
			c.do(f, ln)
			if !c.is(ln) {
				t.Fatalf("setup: the lane is not in the state: %+v", ln)
			}
			if tr := f.m.byID[pre]; f.m.asksFullSnapshot(tr) {
				t.Fatal("setup: the request predicate asks the full snapshot already")
			}
			wantZeroAndFullRestart(t, closeSettled(t, f, 1, 2))
		})
	}
}

// The startup case keeps a timed point: the first full snapshot completed for every session, and
// the lanes take messages. A second subscription opened after it starts at the producer's now.
func TestSettledClose_StartupFirstFullCompletedLanesActiveKeepsTheTimedPoint(t *testing.T) {
	for _, lateSecond := range []bool{false, true} {
		name := "both sessions open at the start"
		if lateSecond {
			name = "second session opened after the first full snapshot"
		}
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			if !lateSecond {
				f.open(2, all)
			}
			f.startFeed()
			f.alive(pre)
			first := f.lastSnapshot(pre)
			f.complete(first, 1, 2)
			f.advance(5 * time.Second)
			if lateSecond {
				f.open(2, all)
			}
			f.alive(pre)
			f.live(1, pre, 0)
			f.live(2, pre, 0)
			if tr := f.m.byID[pre]; tr.active != nil || f.m.asksFullSnapshot(tr) {
				t.Fatal("setup: the first full snapshot is still in flight or asked")
			}
			if point := closeSettled(t, f, 1, 2); point.IsZero() {
				t.Fatal("the point is the zero time, want a timed point")
			}
		})
	}
}

// A close during the first full snapshot in flight is the zero time, and so is one with a second
// lane that missed a full snapshot idle for longer than the maximum inactivity: both accepted (design decision).
func TestSettledClose_StartupFirstFullInFlightOrAnIdleSecondLaneIsTheZeroPoint(t *testing.T) {
	t.Run("first full in flight", func(t *testing.T) {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.open(2, all)
		f.advance(5 * time.Second)
		f.live(1, pre, 0)
		wantZeroAndFullRestart(t, closeSettled(t, f, 1, 2))
	})
	t.Run("second lane idle", func(t *testing.T) {
		// session 2 opened during a full snapshot that completed without it and takes nothing for
		// longer than the maximum inactivity while session 1 does and alives say the producer sends
		f, _ := missedFullQuiet(t)
		f.live(2, pre, 0)
		for range 6 {
			f.advance(5 * time.Second)
			f.alive(pre)
			f.live(1, pre, 0)
		}
		wantZeroAndFullRestart(t, closeSettled(t, f, 1, 2))
	})
}

// A full snapshot in flight and a remaining lane that is late: the lane's late start keeps the
// zero of the request that awaits it even when the session whose gap asked it closed first, and
// lateAsked does not hold it yet (the spell began before the request).
func TestSettledClose_FullSnapshotInFlightOverALateLaneWhoseGapOwnerClosed(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "late lane"
		if held {
			name = "late alive held"
		}
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.alive(pre)
			f.alive(live)
			f.complete(f.lastSnapshot(pre), 1, 2)
			f.complete(f.lastSnapshot(live), 1, 2)
			f.advance(time.Second)
			if held {
				// a take after the completions retires their jumps
				f.live(2, pre, 0)
				f.advance(time.Second)
				at := f.now().Add(-time.Minute)
				f.m.sessionAlive(sid(2), f.gen(2), pre, at, at, f.stamp(), true, true)
			} else {
				f.live(2, pre, 40*time.Second)
			}
			two := f.m.session(sid(2)).lane(pre)
			if two.lateAsked.fullSnapshot() || held && (len(two.held) != 1 || two.lateSet) || !held && !two.lateSet {
				t.Fatalf("setup: held %d lateSet %v lateAsked %v", len(two.held), two.lateSet, two.lateAsked)
			}
			f.lost(1)
			f.reopened(1)
			f.alive(pre)
			tr := f.m.byID[pre]
			if tr.active == nil || !tr.active.after.IsZero() {
				t.Fatalf("setup: no full snapshot in flight (%+v)", tr.active)
			}
			f.close(1)
			if f.m.session(sid(1)) != nil || tr.active == nil || !tr.active.after.IsZero() || f.m.asksFullSnapshot(tr) {
				t.Fatalf("setup: session 1 open or the request gone or still asked (%+v)", tr.active)
			}
			wantZeroAndFullRestart(t, closeSettled(t, f, 2))
		})
	}
}

// A timed recovery in flight over a late lane owes nothing: only a full snapshot in flight does.
func TestSettledClose_TimedRecoveryInFlightOverALateLaneKeepsTheTimedPoint(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.advance(time.Second)
	f.sessionAlive(1, pre)
	f.sessionAlive(2, pre)
	f.live(2, pre, 40*time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	tr := f.m.byID[pre]
	two := f.m.session(sid(2)).lane(pre)
	if tr.active == nil || tr.active.after.IsZero() || !two.lateSet || two.lateAsked.fullSnapshot() {
		t.Fatalf("setup: active %+v late %v lateAsked %v", tr.active, two.lateSet, two.lateAsked)
	}
	if point := closeSettled(t, f, 1, 2); point.IsZero() {
		t.Fatal("the point is the zero time over a timed recovery in flight")
	}
}

// A late alive held while a full snapshot completes, taken before the completion: judging it
// keeps the late start timed, as the settle that judges it later would, and the point is timed.
func TestSettledClose_HeldLateAliveOverACompletedFullSnapshotIsTimed(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.close(2) // session 2's missedFull is no holder here
	f.accept(p)
	f.accept(l)
	f.snapshotCompleteReceived(1, pre, p.requestID)
	f.advance(time.Second)
	// the late alive is taken after the marker and held: a message taken before it is not reported
	at := f.now().Add(-time.Minute)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	f.clock.advance(time.Millisecond) // the completion comes after the take
	asOf := f.m.byID[pre].active.asOf
	f.markerSettled(1, pre, p.requestID)
	f.snapshotComplete(1, live, l.requestID)
	ln := f.m.session(sid(1)).lane(pre)
	if len(ln.held) != 1 || ln.lateAsked.fullSnapshot() || ln.gap != nil || ln.missedFull || ln.checkpoint.IsZero() {
		t.Fatalf("setup: held=%d lateAsked=%v gap=%+v missedFull=%v checkpoint=%s", len(ln.held), ln.lateAsked, ln.gap, ln.missedFull, fmtTime(ln.checkpoint))
	}
	if tr := f.m.byID[pre]; tr.active != nil || f.m.asksFullSnapshot(tr) {
		t.Fatal("setup: the full snapshot is not complete or still asked")
	}
	point := closeSettled(t, f, 1)
	if point.IsZero() || point.After(asOf) {
		t.Errorf("the point is %s, want a timed start no later than the snapshot's own time %s", fmtTime(point), fmtTime(asOf))
	}
	if first := restartFirstRequest(t, point); first.after.IsZero() {
		t.Errorf("the restart asks a full snapshot, want a timed start")
	}
}

// A full snapshot that ended without reaching a lane (ended.undelivered) next to a late alive the
// lane holds: judging the alive takes the ended recovery's start (heldAsked) into lateAsked. The
// state is built on the machine: the ended record is planted for session 1, as a recovery that
// session awaited and never saw would leave it.
func TestSettledClose_RefusedFullSnapshotUndeliveredToALaneHoldingALateAlive(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.advance(time.Second)
	tr := f.m.byID[pre]
	tr.ended = append(tr.ended, ended{requestID: 9999, undelivered: map[uuid.UUID]bool{sid(1): true}})
	at := f.now().Add(-time.Minute)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	ln := f.m.session(sid(1)).lane(pre)
	if len(ln.held) != 1 || ln.lateSet || ln.gap != nil || f.m.asksFullSnapshot(tr) || tr.active != nil {
		t.Fatalf("setup: held %d lateSet %v gap %v", len(ln.held), ln.lateSet, ln.gap)
	}
	wantZeroAndFullRestart(t, closeSettled(t, f, 1))
}

// A producer enabled all along and a lane that is quiet and caught up owes nothing: the settle
// changes no timed point where nothing could open a gap.
func TestSettledClose_QuietLaneThatMissedNothingKeepsTheTimedPoint(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.advance(time.Second)
	f.alive(pre)
	f.live(1, pre, 0)
	if point := closeSettled(t, f, 1); point.IsZero() {
		t.Fatal("the point is the zero time")
	}
}

// The fallback of a close that left facts unhandled: the zero time for a producer that had a full
// snapshot asked since the feed started or whose seed is the zero time with a first recovery
// pending, the point's rule for the others.
func TestUnhandledAtClose_FallbackIsTheZeroTimeForWhatTheFactsCouldHaveAsked(t *testing.T) {
	t.Run("a full snapshot was asked", func(t *testing.T) {
		f := upWith(t, all)
		f.clock.advance(10 * time.Minute)
		f.alive(pre)
		f.live(1, pre, 0)
		if point, _ := f.resume(pre); point.IsZero() || !f.m.byID[pre].fullAsked {
			t.Fatalf("setup: point %s fullAsked %v", fmtTime(point), f.m.byID[pre].fullAsked)
		}
		f.m.beginClosing()
		f.m.unhandledAtClose(nil)
		if got, _ := f.out.lastPoint(pre); !got.IsZero() {
			t.Fatalf("the point is %s, want the zero time", fmtTime(got))
		}
	})
	t.Run("a zero seed with the first recovery pending", func(t *testing.T) {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		tr := f.m.byID[pre]
		tr.fullAsked = false // as a first request that is not asked yet leaves it
		if tr.everRecovered || !f.m.clientStart(tr).IsZero() {
			t.Fatalf("setup: everRecovered %v clientStart %s", tr.everRecovered, fmtTime(f.m.clientStart(tr)))
		}
		published := time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC)
		tr.published = &published
		f.m.beginClosing()
		f.m.unhandledAtClose(nil)
		if tr.published == nil || !tr.published.IsZero() {
			t.Fatalf("the point is %v, want the zero time", tr.published)
		}
	})
	t.Run("recovered, no full snapshot asked: the rule for the others", func(t *testing.T) {
		f := upWith(t, all)
		f.clock.advance(10 * time.Minute)
		f.alive(pre)
		f.live(1, pre, 0)
		point, _ := f.resume(pre)
		f.m.byID[pre].fullAsked = false
		f.m.beginClosing()
		f.m.unhandledAtClose(map[int]time.Time{pre: point.Add(-time.Minute)})
		got, _ := f.out.lastPoint(pre)
		if got.IsZero() || !got.Equal(point.Add(-time.Minute)) {
			t.Fatalf("the point is %s, want %s", fmtTime(got), fmtTime(point.Add(-time.Minute)))
		}
	})
}

// A step of the settle on its own: it judges what is held, leaves the lane's held list empty, and
// only from then on does the zero of a late lane count (the drain's own publishes do not).
func TestSettleAtClose_JudgesHeldAlivesAndDecidesTheRestOverTheSettledState(t *testing.T) {
	f, ln := missedFullQuiet(t)
	at := f.now().Add(-time.Minute)
	f.m.sessionAlive(sid(2), f.gen(2), pre, at, at, f.stamp(), true, true)
	if len(ln.held) != 1 {
		t.Fatal("setup: nothing held")
	}
	f.m.beginClosing()
	f.m.publishResumePoints()
	if got, _ := f.out.lastPoint(pre); got.IsZero() {
		t.Fatal("before the settle the point is already the zero time: the drain's publishes would lose a timed point for good")
	}
	f.m.settleAtClose()
	if len(ln.held) != 0 || !ln.lateSet {
		t.Fatalf("after the settle held %d lateSet %v, want none held and a late start", len(ln.held), ln.lateSet)
	}
	f.m.publishResumePoints()
	if got, _ := f.out.lastPoint(pre); !got.IsZero() {
		t.Fatalf("after the settle the point is %s, want the zero time", fmtTime(got))
	}
}

// The drain's own publishes, before the settle, do not carry the settled terms: a lane that is
// late by the flag alone holds the timed point until the settle has judged what is held, as the
// zero is final once published while the feed closes.
func TestSettleAtClose_TheSettledTermsCountOnlyOnceSettled(t *testing.T) {
	f, ln := missedFullQuiet(t)
	at := f.now().Add(-40 * time.Second)
	f.m.sample(f.m.session(sid(2)), ln, f.m.byID[pre], at, f.stamp())
	f.advance(time.Second)
	if !ln.late || f.m.owesFullSnapshot(f.m.byID[pre]) {
		t.Fatalf("setup: late %v owes %v", ln.late, f.m.owesFullSnapshot(f.m.byID[pre]))
	}
	f.m.beginClosing()
	f.m.publishResumePoints()
	if got, _ := f.out.lastPoint(pre); got.IsZero() {
		t.Fatal("before the settle the point is the zero time")
	}
	f.m.settleAtClose()
	f.m.publishResumePoints()
	if got, _ := f.out.lastPoint(pre); !got.IsZero() {
		t.Fatalf("after the settle the point is %s, want the zero time", fmtTime(got))
	}
}
