package recovery

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// A start the client sets later than the first recovery's, while that recovery is in flight, is
// the start of the follow-up the renumbered gap asks for: the first recovery, completed, gave
// the lane everything from its own start on, so the start it asked from is not kept for a
// retry that a completion makes needless. A recovery that fails instead keeps it.
func TestRound24_ALaterSeedAfterACompletedTimedFirstRecoveryAsksFromTheSeed(t *testing.T) {
	for _, ends := range []string{"completes", "refused"} {
		t.Run(ends, func(t *testing.T) {
			f := newFeed(t)
			seed := f.now().Add(-30 * time.Minute)
			f.cat.from[pre] = seed
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			first := f.lastSnapshot(pre)
			later := f.now().Add(-10 * time.Minute)
			f.m.rewind(pre, later, f.stamp())
			if p, ok := f.resume(pre); !ok || !p.Equal(seed) {
				t.Errorf("the point while the first request is in flight is %s (%v), want the original seed %s", fmtTime(p), ok, fmtTime(seed))
			}
			n := len(f.snapshots(pre))
			if ends == "completes" {
				f.accept(first)
				f.snapshotComplete(1, pre, first.requestID)
			} else {
				f.refuse(first)
				f.advance(time.Minute)
				f.alive(pre)
				f.m.tick()
			}
			if len(f.snapshots(pre)) <= n {
				t.Fatalf("no follow-up request was issued (%d requests)", len(f.snapshots(pre)))
			}
			second := f.lastSnapshot(pre)
			p, ok := f.resume(pre)
			if ends == "completes" {
				expectTime(t, second.after, later, "the follow-up's start")
				if !ok || !p.Equal(later) {
					t.Errorf("the resume point is %s (%v), want the client's start %s", fmtTime(p), ok, fmtTime(later))
				}
			} else {
				if second.after.After(seed) {
					t.Errorf("the retry of a refused recovery starts %s, after the first's start %s", fmtTime(second.after), fmtTime(seed))
				}
				if !ok || !p.Equal(seed) {
					t.Errorf("the resume point after the refusal is %s (%v), want the original seed %s", fmtTime(p), ok, fmtTime(seed))
				}
			}
		})
	}
}

// A lane late before another session's gap makes a timed recovery, with that session closing
// while the request is in flight: the running machine would give the lane the request's start
// when the recovery ends (lateOverRecovery) and ask from it, so the close, which ends the
// recovery the same way, publishes no later a point than the request's start.
func TestRound24_ALateLaneOverATimedRecoveryWhoseGapOwnerClosedKeepsTheRequestsStart(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(live)
	f.live(1, live, 0)
	f.live(2, live, 0)
	f.runWithAlives(30 * time.Second)
	f.lost(2)
	f.advance(5 * time.Second)
	f.alive(live)
	f.live(1, live, 0)
	f.reopened(2)
	f.advance(10 * time.Second)
	f.alive(live)
	req := f.lastSnapshot(live)
	if req.after.IsZero() || f.inFlight(live) == 0 {
		t.Fatalf("setup: no timed recovery in flight (%s)", fmtTime(req.after))
	}
	l := laneOf(f, 1, live)
	l.lateSet, l.lateFrom = true, f.now().Add(-2*time.Second)
	if !l.lateFrom.After(req.after) {
		t.Fatalf("setup: the late start %s is not after the request's %s", fmtTime(l.lateFrom), fmtTime(req.after))
	}
	f.close(2)
	f.m.publishResumePoints()
	f.m.beginClosing()
	if f.inFlight(live) == 0 {
		t.Fatal("setup: the recovery ended with the session")
	}
	requests, ends, statuses := len(f.out.calls), len(f.out.finishes), len(f.out.statuses)
	f.m.settleAtClose()
	f.m.publishResumePoints()
	if len(f.out.calls) != requests || len(f.out.finishes) != ends || len(f.out.statuses) != statuses {
		t.Errorf("the close sent something out: %d requests, %d ends, %d statuses before, %d, %d, %d after",
			requests, ends, statuses, len(f.out.calls), len(f.out.finishes), len(f.out.statuses))
	}
	if point, ok := f.out.lastPoint(live); !ok || point.After(req.after) {
		t.Errorf("the point at the close is %s (%v), after the request's start %s", fmtTime(point), ok, fmtTime(req.after))
	}
}

// A full snapshot over two lanes' gaps is refused, or its answer is an error, after the lane
// that forced it closed: the gap of the lane that stays has no zero of its own, and the retry
// is the full snapshot all the same, as after a timeout. A timed request that is refused keeps
// its timed retry.
func TestRound24_AFullSnapshotThatFailsKeepsBeingAskedForAfterItsLaneClosed(t *testing.T) {
	for _, how := range []string{"refused", "timed out"} {
		t.Run(how, func(t *testing.T) {
			f := twoLanesLostUnderAFull(t)
			f.close(1)
			req := f.lastSnapshot(live)
			n := len(f.snapshots(live))
			if how == "refused" {
				f.refuse(req)
			}
			for i := 0; i < 400 && len(f.snapshots(live)) == n; i++ {
				f.advance(5 * time.Second)
				f.alive(live)
				f.m.tick()
			}
			if len(f.snapshots(live)) == n {
				t.Fatal("no retry was issued")
			}
			if r := f.lastSnapshot(live); !r.after.IsZero() {
				t.Errorf("the retry starts %s, not a full snapshot", fmtTime(r.after))
			}
		})
	}
}

// A refused timed request keeps its own rule: the retry stays timed.
func TestRound24_ARefusedTimedRequestStillRetriesTimed(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(live)
	f.live(1, live, 0)
	f.live(2, live, 0)
	f.runWithAlives(30 * time.Second)
	f.lost(2)
	f.reopened(2)
	f.advance(10 * time.Second)
	f.alive(live)
	req := f.lastSnapshot(live)
	if req.after.IsZero() {
		t.Fatal("setup: the request is a full snapshot")
	}
	n := len(f.snapshots(live))
	f.refuse(req)
	for i := 0; i < 400 && len(f.snapshots(live)) == n; i++ {
		f.advance(5 * time.Second)
		f.alive(live)
		f.m.tick()
	}
	if len(f.snapshots(live)) == n {
		t.Fatal("no retry was issued")
	}
	if r := f.lastSnapshot(live); r.after.IsZero() {
		t.Errorf("the retry of a refused timed request is a full snapshot")
	}
}

// The reset the net would have made while the feed closes opens the lane's gap from the earliest
// timed start the lane holds (a late lane's lateAsked, an undelivered recovery), as the running
// reset does (gap.start of the gap trigger builds), so the point the close publishes is no
// later than that start, whether the reset is pending as the close begins or the net reaches it
// while closing.
func TestRound24_TheResetTheNetWouldHaveMadeKeepsTheTimedStartsTheLaneHolds(t *testing.T) {
	sequence := func(f *feed) []fact {
		deliver := func(p int, age time.Duration) fact {
			return factProcessed{gen: f.gen(2), session: sid(2), producer: p, generatedAt: f.now().Add(-age), taken: f.stamp()}
		}
		first := deliver(pre, 15*time.Second)
		f.clock.advance(2 * time.Second)
		second := deliver(pre, 15*time.Second)
		f.clock.advance(time.Second)
		return []fact{first, second}
	}
	// where the earlier timed start comes from: the late lane's own record of it, or only a
	// recovery that ended without reaching the lane (an undelivered record, or what its eviction
	// left owed), with no late start or gap that lowers the point by itself
	setup := func(t *testing.T, source string) (*feed, time.Time) {
		f := laneHoldingATimedJump(t)
		l := laneOf(f, 2, live)
		earlier := l.checkpoint.Add(-30 * time.Second)
		l.lateSet, l.lateFrom = true, l.checkpoint
		switch source {
		case "lateAsked":
			l.lateAsked = starts{earlier}
		case "owed":
			l.owed = starts{earlier}
		case "undelivered":
			f.m.remember(f.m.byID[live], ended{requestID: 900, seq: 900, retry: retryRange{after: earlier},
				undelivered: map[uuid.UUID]bool{sid(2): true}})
		}
		if m := f.m; !earlier.Before(m.lossStart(f.m.session(sid(2)), l)) {
			t.Fatalf("setup: %s is not before the loss start %s", fmtTime(earlier), fmtTime(m.lossStart(f.m.session(sid(2)), l)))
		}
		return f, earlier
	}
	for _, source := range []string{"lateAsked", "owed", "undelivered"} {
		control, earlier := setup(t, source)
		for _, d := range sequence(control) {
			runningHandles(control, d)
		}
		s := control.m.session(sid(2))
		if s.pending == nil {
			t.Fatalf("%s: setup: the running net did not start a reset", source)
		}
		if g := laneOf(control, 2, live).gap; g == nil || g.start().After(earlier) {
			t.Fatalf("%s: setup: the running reset's gap of the live lane is %+v, want a start no later than %s", source, g, fmtTime(earlier))
		}
	}
	for _, c := range []struct {
		source  string
		pending bool
	}{{"lateAsked", true}, {"lateAsked", false}, {"owed", true}, {"owed", false}, {"undelivered", true}, {"undelivered", false}} {
		pending := c.pending
		f, earlier := setup(t, c.source)
		facts := sequence(f)
		if pending {
			for _, d := range facts {
				runningHandles(f, d)
			}
			f.m.beginClosing()
		} else {
			f.m.beginClosing()
			for _, d := range facts {
				f.m.sampleAtClose(d)
			}
		}
		if !f.m.session(sid(2)).wouldReset {
			t.Fatal("setup: the close did not note the reset the net would have made")
		}
		if l := laneOf(f, 2, live); !l.resetNoted || l.resetFrom.After(earlier) {
			t.Errorf("%s, pending at the close %v: the reset the net would have made opens the gap from %s, after the timed start %s",
				c.source, pending, fmtTime(l.resetFrom), fmtTime(earlier))
		}
		f.m.quietLanesAtClose()
		f.m.settleAtClose()
		f.m.publishResumePoints()
		if point, ok := f.out.lastPoint(live); !ok || point.After(earlier) {
			t.Errorf("%s, pending at the close %v: the point is %s (%v), after the timed start %s", c.source, pending, fmtTime(point), ok, fmtTime(earlier))
		}
	}
}

// After the refusal of a full snapshot whose lane closed, the point a restart starts from is the
// zero time at the close, as it is after a timeout.
func TestRound24_APointAfterARefusedFullSnapshotOfAClosedLaneIsTheZeroTime(t *testing.T) {
	f := twoLanesLostUnderAFull(t)
	f.close(1)
	f.refuse(f.lastSnapshot(live))
	f.m.beginClosing()
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	if point, ok := f.out.lastPoint(live); !ok || !point.IsZero() {
		t.Errorf("the point at the close after the refusal is %s (%v), want the zero time", fmtTime(point), ok)
	}
}

// A timed first recovery that fails after the lane saw its marker keeps the start it asked
// from for the retry, though a later client start replaced the seed: only a completion takes it
// off.
func TestRound24_ALaterSeedKeepsTheFirstStartWhenTheRecoveryFails(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-30 * time.Minute)
	f.cat.from[pre] = seed
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	first := f.lastSnapshot(pre)
	f.m.rewind(pre, f.now().Add(-10*time.Minute), f.stamp())
	f.accept(first)
	f.snapshotCompleteReceived(1, pre, first.requestID)
	if a := f.m.byID[pre].active; a == nil || !a.seen[sid(1)] {
		t.Fatal("setup: the lane did not see the marker")
	}
	n := len(f.snapshots(pre))
	tr := f.m.byID[pre]
	f.m.failed(tr, tr.active, f.m.mono(), "test", endedTimedOut)
	for i := 0; i < 60 && len(f.snapshots(pre)) == n; i++ {
		f.advance(5 * time.Second)
		f.alive(pre)
		f.m.tick()
	}
	if len(f.snapshots(pre)) == n {
		t.Fatal("no retry was issued")
	}
	if r := f.lastSnapshot(pre); r.after.After(seed) {
		t.Errorf("the retry of the failed recovery starts %s, after its start %s", fmtTime(r.after), fmtTime(seed))
	}
}
