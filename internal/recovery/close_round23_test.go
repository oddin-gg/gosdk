package recovery

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// An undelivered timed recovery that its record's eviction left owed by the lane is asked from
// again by the recovery of the gap that a loss of the lane's queue opens, whatever the lane's
// checkpoint says by then, and the resume point published does not pass it.
func TestRound23_OwedStartOfAnEvictedRecordDrivesTheRequestAndThePoint(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.advance(10 * time.Second)
	f.alive(live)
	tr := f.m.byID[live]
	start := f.now().Add(-time.Minute)
	f.m.remember(tr, ended{requestID: 100, seq: 100, retry: retryRange{after: start}, undelivered: map[uuid.UUID]bool{sid(1): true}})
	for i := 1; i <= endedRemembered; i++ {
		f.m.remember(tr, ended{requestID: 100 + i, seq: uint64(100 + i), retry: retryRange{after: f.now()}})
	}
	f.advance(30 * time.Second)
	f.alive(live)
	f.live(1, live, 0)
	if c, _ := f.checkpoint(1, live); !c.After(start) {
		t.Fatalf("setup: the checkpoint %s is not past the owed start %s", fmtTime(c), fmtTime(start))
	}
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Second)
	f.alive(live)
	f.m.tick()
	r := f.lastSnapshot(live)
	if r.after.IsZero() || r.after.After(start) {
		t.Errorf("the request starts %s, after the owed start %s", fmtTime(r.after), fmtTime(start))
	}
	if got, ok := f.resume(live); !ok || got.After(start) {
		t.Errorf("the point published is %s (%v), after the owed start %s", fmtTime(got), ok, fmtTime(start))
	}
}

// twoLanesLostUnderAFull is two recovered sessions that lose their queues, session 1's lane of the
// live producer holding a full snapshot through a completion's jump and session 2's with a timed
// gap. Both reopen, so one full snapshot is asked for that covers both gaps, and is in flight.
func twoLanesLostUnderAFull(t *testing.T) *feed {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(live)
	f.live(1, live, 0)
	f.live(2, live, 0)
	one := laneOf(f, 1, live)
	f.advance(time.Second)
	one.jump(f.m.mono(), starts(nil).with(time.Time{}), nil, repeatStart{}, one.checkpoint, one.checkpoint, false)
	f.advance(time.Second)
	one.checkpoint = f.now()
	f.lost(1)
	f.lost(2)
	f.reopened(1)
	f.reopened(2)
	f.advance(10 * time.Second)
	f.alive(live)
	if g := laneOf(f, 2, live).gap; g == nil || g.asked.fullSnapshot() {
		t.Fatalf("setup: session 2's gap %+v is not a timed one", g)
	}
	if r := f.lastSnapshot(live); !r.after.IsZero() || f.inFlight(live) == 0 {
		t.Fatalf("setup: the request in flight starts %s, want a full snapshot", fmtTime(r.after))
	}
	return f
}

// The session whose lane forced a full snapshot closes before the other sees its marker: the gap
// the full snapshot covers of the remaining lane is one the running machine asks the zero for if
// the recovery is given up (askedAgainFrom), so the point the close publishes is the zero time.
func TestRound23_ACoveredGapOwesTheFullSnapshotAfterTheLaneThatForcedItClosed(t *testing.T) {
	control := twoLanesLostUnderAFull(t)
	control.close(1)
	control.m.giveUp(control.m.byID[live], control.m.mono(), "test", false)
	if !control.m.asksFullSnapshot(control.m.byID[live]) {
		t.Fatal("setup: the running machine does not ask a full snapshot again for the covered gap")
	}

	f := twoLanesLostUnderAFull(t)
	f.m.beginClosing()
	f.close(1)
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	if point, ok := f.out.lastPoint(live); !ok || !point.IsZero() {
		t.Errorf("the point at the close is %s (%v), want the zero time", fmtTime(point), ok)
	}
}

// A delivery taken late, by an offset known at the take, is late-start evidence when its
// handling finds the current offset expired: no alive came while it waited. Whether the lane is
// caught up, and the net, still need a fresh offset, but the evidence is not thrown away.
func TestRound23_AStaleOffsetAtTheHandlingKeepsTheLatenessTheTakeShowed(t *testing.T) {
	for _, name := range []string{"live", "held alive"} {
		t.Run(name, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 60)
			f.open(1, all)
			f.startFeed()
			f.bothUp(1)
			f.runWithAlives(30 * time.Second)
			tr := f.m.byID[live]
			generated := f.now().Add(-70 * time.Second)
			taken := f.stamp()
			taken.offset, taken.known = tr.offset, true
			// the current offset, which expires, would show the delivery on time: only the
			// offset known at the take shows it 70 s late
			tr.offset.offset += 90 * time.Second
			f.advance(25 * time.Second)
			if m := f.m; m.offsetFresh(tr, m.mono()) {
				t.Fatal("setup: the current offset is fresh")
			}
			if age := f.m.ageOf(tr, generated, f.stamp()); age > 10*time.Second {
				t.Fatalf("setup: the current offset shows the delivery %s old, not on time", age)
			}
			if name == "live" {
				f.m.processed(sid(1), f.gen(1), live, generated, generated, taken, 0)
			} else {
				f.m.sessionAlive(sid(1), f.gen(1), live, generated, generated, taken, true, true)
			}
			if l := laneOf(f, 1, live); !l.lateSet && !(l.gap != nil) && len(l.held) == 0 {
				t.Errorf("the delivery taken 70s late left no late start, held alive or gap: lane %+v", l)
			}
		})
	}
}

// The opposite skew: a delivery taken on time, by an offset known at the take, is no late-start
// evidence when its handling finds the current offset expired and showing it old: the take-time
// offset alone judges it, as it makes a late one late (lateAge). No lateness, gap, reset or
// request follows.
func TestRound25_AnExpiredOffsetThatShowsAnOnTimeTakeOldMakesNoEvidence(t *testing.T) {
	for _, name := range []string{"live", "held alive"} {
		t.Run(name, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 60)
			f.open(1, all)
			f.startFeed()
			f.bothUp(1)
			f.runWithAlives(30 * time.Second)
			tr := f.m.byID[live]
			generated := f.now()
			taken := f.stamp()
			taken.offset, taken.known = tr.offset, true
			// the current offset, which expires, would show the delivery far older than
			// maxInactivity; the offset known at the take shows it on time
			tr.offset.offset -= 90 * time.Second
			f.advance(25 * time.Second)
			if m := f.m; m.offsetFresh(tr, m.mono()) {
				t.Fatal("setup: the current offset is fresh")
			}
			if age := f.m.ageOf(tr, generated, taken); age <= f.m.settings.maxInactivity {
				t.Fatalf("setup: the current offset shows the delivery %s old, not late", age)
			}
			requests := len(f.snapshots(live))
			if name == "live" {
				f.m.processed(sid(1), f.gen(1), live, generated, generated, taken, 0)
			} else {
				f.m.sessionAlive(sid(1), f.gen(1), live, generated, generated, taken, true, true)
			}
			l := laneOf(f, 1, live)
			if l.lateSet || l.gap != nil || len(f.snapshots(live)) != requests || f.m.session(sid(1)).pending != nil {
				t.Errorf("the on-time take left evidence: lane %+v, %d new requests", l, len(f.snapshots(live))-requests)
			}
		})
	}
}

// The close still counts a delivery late whose age no fresh offset shows, as before: a take-time
// offset that says on time does not make it on time while the current one is expired (the close
// errs toward the earlier point, lateUnknownAtClose), for a live delivery and for a held alive.
func TestRound23_TheCloseStillCountsAStaleOffsetDeliveryLate(t *testing.T) {
	for _, name := range []string{"live", "held alive"} {
		t.Run(name, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 60)
			f.open(1, all)
			f.startFeed()
			f.bothUp(1)
			f.runWithAlives(30 * time.Second)
			tr := f.m.byID[live]
			generated := f.now()
			taken := f.stamp()
			taken.offset, taken.known = tr.offset, true
			f.advance(25 * time.Second)
			f.m.beginClosing()
			if name == "live" {
				f.m.sampleAtClose(factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: generated, taken: taken})
			} else {
				f.m.sampleAtClose(factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: generated, taken: taken, subscribed: true, held: true})
			}
			if l := laneOf(f, 1, live); !l.lateSet {
				t.Errorf("the close left a delivery of an expired offset on time: lane %+v", l)
			}
		})
	}
}

// A gap of the producer, or the client's rewind, that a full snapshot in flight covers owes the
// zero at the settled close, as a lane's gap does (the close ends the recovery as a given-up one
// ends, so the gap asks the full snapshot again); one the request does not cover does not.
func TestRound23_AProducersGapOrRewindCoveredByAFullOwesItAtTheSettledClose(t *testing.T) {
	for _, which := range []string{"gap", "rewind"} {
		for _, covered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s covered=%v", which, covered), func(t *testing.T) {
				f := newFeedWith(t, defaultSettings(), 60)
				f.open(1, all)
				f.startFeed()
				f.alive(live)
				tr := f.m.byID[live]
				if tr.active == nil || !tr.active.after.IsZero() {
					t.Fatal("setup: no full snapshot in flight")
				}
				f.close(1)
				g := &gap{from: f.now().Add(-time.Minute), seq: tr.active.covers}
				if !covered {
					g.seq++
				}
				if which == "gap" {
					tr.gap, tr.rewind = g, nil
				} else {
					tr.gap, tr.rewind = nil, g
				}
				if f.m.owesFullSnapshot(tr) {
					t.Error("the running machine owes the zero before the close settles")
				}
				f.m.settleAtClose()
				if got := f.m.owesFullSnapshot(tr); got != covered {
					t.Errorf("owes the zero at the settled close: %v, want %v", got, covered)
				}
			})
		}
	}
}

// The resume point does not pass the earliest start a gap of the producer, or the rewind, asks for
// again.
func TestRound23_TheResumePointReadsTheStartsAProducersGapOrRewindAsksAgain(t *testing.T) {
	for _, which := range []string{"gap", "rewind"} {
		t.Run(which, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 60)
			f.open(1, all)
			f.startFeed()
			f.bothUp(1)
			f.advance(time.Minute)
			f.alive(live)
			f.live(1, live, 0)
			tr := f.m.byID[live]
			earlier := f.now().Add(-30 * time.Second)
			g := &gap{from: f.now().Add(-5 * time.Second), seq: f.m.gapSeq + 1, asked: starts{earlier}}
			if which == "gap" {
				tr.gap, tr.rewind = g, nil
			} else {
				tr.gap, tr.rewind = nil, g
			}
			if point, ok := f.m.resumePoint(tr); !ok || point.After(earlier) {
				t.Errorf("the point is %s (%v), after the start %s the %s asks again", fmtTime(point), ok, fmtTime(earlier), which)
			}
		})
	}
}

// A late lane's start keeps where the recoveries its queue may have lost asked from (lateAsked),
// and the delay recovery of the gap it becomes asks from there; the resume point does not pass it
// while the lane is late.
func TestRound23_TheResumePointReadsWhatALateLaneAsksAgain(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(time.Minute)
	f.live(1, live, 0)
	tr := f.m.byID[live]
	if tr.gap != nil || laneOf(f, 1, live).gap != nil || tr.rewind != nil {
		t.Fatal("setup: a gap is open")
	}
	l := laneOf(f, 1, live)
	earlier := l.checkpoint.Add(-30 * time.Second)
	l.lateSet, l.lateFrom, l.lateAsked = true, l.checkpoint.Add(-5*time.Second), starts{earlier}
	if point, ok := f.m.resumePoint(tr); !ok || !point.Equal(earlier) {
		t.Errorf("the point is %s (%v), not the start %s the late lane asks again", fmtTime(point), ok, fmtTime(earlier))
	}
}
