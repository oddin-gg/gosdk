package recovery

import (
	"fmt"
	"testing"
	"time"
)

// laneGapClamped has a lane gap alone older than the window (the producer has none of its own):
// the client enabled the producer seventy minutes after its start, and the first alive, stamped
// five seconds ahead, asks for the lane's gap clamped to the window's edge. The API takes the
// request.
func laneGapClamped(t *testing.T, sessions ...int) (*feed, snapshotRequest) {
	t.Helper()
	return laneGapClampedWith(t, defaultSettings(), sessions...)
}

// laneGapClampedWith is laneGapClamped with the settings given.
func laneGapClampedWith(t *testing.T, settings recoverySettings, sessions ...int) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, settings, 60)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	for _, n := range sessions {
		f.open(n, all)
	}
	f.startFeed()
	f.clock.advance(2 * time.Second)
	f.cat.setDisabled(live, true)
	f.advance(70 * time.Minute)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	first := f.lastSnapshot(live)
	expect(t, f.m.byID[live].gap == nil, true, "the producer has no gap of its own")
	expect(t, first.after.After(laneOf(f, sessions[0], live).gap.from), true, "the recovery is clamped to the window")
	f.accept(first)
	expect(t, covered(f, sessions[0]), true, "the recovery covers the lane's gap")
	return f, first
}

func covered(f *feed, n int) bool {
	g, a := laneOf(f, n, live).gap, f.m.byID[live].active
	return g != nil && a != nil && g.seq <= a.covers
}

// A producer that has not completed a first recovery: the client sets a start earlier than the
// seed while the clamped recovery of the lane's gap is in flight. The lane's gap is renumbered
// to the new start, which the recovery does not cover, and keeps where the recovery asked: given
// up at silence, the one asked for again starts there, not at the window's edge as it is then.
func TestMachine_AStartSetWhileAClampedFirstRecoveryIsInFlightKeepsWhereItAsked(t *testing.T) {
	f, first := laneGapClamped(t, 1)
	expect(t, f.m.byID[live].everRecovered, false, "no recovery has completed")
	f.advance(time.Second)
	f.m.rewind(live, f.now().Add(-4*time.Hour), f.stamp())
	expect(t, covered(f, 1), false, "the renumbered gap is no longer covered")
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}

// A recovery the API took and the session dropped without reaching it ended long ago, a later
// one is in flight and covers the lane's gap, and the session's drop of the old one is only
// found now (recoveryDiscarded): the retry joins and renumbers the gap the recovery in flight
// covers, and must keep where that one asked, which lies past the start of the old one, now out
// of the window.
func TestMachine_ARetryOfAnEndedRecoveryRenumberingAGapTheRecoveryInFlightCoversKeepsWhereItAsked(t *testing.T) {
	f, first := laneGapClamped(t, 1)
	// the alives go on, no snapshot_complete comes: each recovery times out, is asked for again,
	// and the first ones leave the window
	f.runWithAlives(61 * time.Minute)
	for id, n := f.lastSnapshot(live).requestID, 0; f.lastSnapshot(live).requestID == id && n < 2000; n++ {
		f.runWithAlives(time.Second)
	}
	second := f.lastSnapshot(live)
	expect(t, second.requestID != first.requestID, true, "asked again")
	f.accept(second)
	f.advance(5 * time.Second)
	expect(t, covered(f, 1), true, "the recovery in flight covers the lane's gap")
	old := 0
	for _, e := range f.m.byID[live].ended {
		if e.requestID != second.requestID && e.undelivered[sid(1)] && e.retry.after.Before(second.after.Add(-time.Minute)) {
			old = e.requestID
		}
	}
	expect(t, old != 0, true, "an ended recovery the session did not receive, from before the window")
	f.m.recoveryDiscarded(sid(1), live, old)
	expect(t, covered(f, 1), false, "the retry renumbered the gap")
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != second.requestID, true, "asked for again")
	expectTime(t, again.after, second.after, "from where the given-up recovery asked")
}

// The lane's gap alone, covered by the clamped recovery in flight, and the session's queue is
// lost: the gap is renumbered with the loss's, and the recovery given up with it asks again
// from where it asked.
func TestMachine_AQueueLostWhileAClampedRecoveryOfALaneGapAloneIsInFlightAsksAgainFromWhereItAsked(t *testing.T) {
	f, first := laneGapClamped(t, 1)
	f.advance(5 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.advance(25 * time.Second)
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}

// A lane that was late when the clamped recovery of its gap went out (after a refusal), and
// is on time while it is in flight, keeps its late start: the recovery still covers the gap, and
// once it is given up the recovery asked for again starts no later than where it asked.
func TestDelay_ALaneLateBeforeAClampedRecoveryIsOnTimeWhileItIsInFlightAsksAgainNoLaterThanItAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.from[live] = f.now().Add(-5 * time.Second)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(2 * time.Second)
	f.live(1, live, 0)
	f.cat.setDisabled(live, true)
	f.advance(70 * time.Minute)
	f.cat.setDisabled(live, false)
	f.clock.advance(time.Second)
	f.aliveOffBy(live, 5*time.Second, true)
	refused := f.lastSnapshot(live)
	f.refuse(refused)
	f.live(1, live, time.Minute)
	for range 15 {
		f.advance(time.Second)
		f.alive(live)
	}
	first := f.lastSnapshot(live)
	expect(t, first.requestID != refused.requestID, true, "asked again")
	f.accept(first)
	expect(t, laneOf(f, 1, live).lateSet, true, "the lane is late")
	expect(t, covered(f, 1), true, "the recovery covers the lane's gap")
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	f.advance(10 * time.Millisecond)
	expect(t, covered(f, 1), true, "the late start keeps the gap the recovery covers")
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expect(t, !again.after.After(first.after), true, "no later than where the given-up recovery asked")
}

// A lane gap the enables opened after the clamped recovery in flight was asked is no gap that
// recovery covers: when the recovery is given up, the gap takes nothing of where it asked (the
// producer's own gap does).
func TestMachine_AGapOpenedAfterTheRequestTakesNoStartOfTheRecoveryGivenUp(t *testing.T) {
	f, clamped := clampedFeed(t, 1)
	f.accept(clamped)
	f.cat.setDisabled(live, true)
	f.advance(5 * time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	l := laneOf(f, 1, live)
	expect(t, l.gap != nil, true, "the enable's gap is open")
	expect(t, l.gap.seq > f.m.byID[live].active.covers, true, "the recovery in flight does not cover it")
	f.advance(25 * time.Second)
	expect(t, f.m.byID[live].active == nil, true, "given up")
	expect(t, len(l.gap.asked), 0, "starts the gap took")
}

// A producer gap opened by an unsubscribed alive or by silence after the request of a clamped
// recovery that covers a lane's gap alone is no gap that recovery covered: given up, it takes
// nothing of where it asked.
func TestMachine_AProducerGapOpenedAfterTheRequestTakesNothingOfTheRecoveryGivenUp(t *testing.T) {
	for _, how := range []string{"unsubscribed accepted", "unsubscribed before acceptance", "silence"} {
		t.Run(how, func(t *testing.T) {
			f, first := laneGapClamped(t, 1)
			tr := f.m.byID[live]
			expect(t, tr.gap == nil, true, "no producer gap yet")
			switch how {
			case "unsubscribed accepted":
				f.advance(time.Second)
				f.unsubscribed(live)
			case "unsubscribed before acceptance":
				// a fresh recovery, not accepted yet, then the alive
				f.m.answered(first.requestID, fmt.Errorf("503"))
				for range 900 {
					if f.lastSnapshot(live).requestID != first.requestID {
						break
					}
					f.runWithAlives(time.Second)
				}
				expect(t, f.lastSnapshot(live).requestID != first.requestID, true, "asked again")
				f.unsubscribed(live)
			case "silence":
				f.advance(30 * time.Second)
			}
			if tr.gap == nil {
				t.Skip("no producer gap opened")
			}
			if tr.active != nil && tr.gap.seq <= tr.active.covers {
				t.Skip("covered")
			}
			f.advance(30 * time.Second)
			expect(t, len(tr.gap.asked), 0, "starts the producer gap took of a recovery it did not ask for")
		})
	}
}

// A client's rewind older than the window is covered by the clamped recovery of the gap that
// session 1's lost queue left, while session 2 has no gap. Session 1 closes before the
// recovery is given up, and with it the gap that carried the start: the rewind keeps where the
// recovery asked, so the one asked for again starts there, not at the window's edge as it is
// then, which lies later.
func TestMachine_ARewindCoveredByAClampedRecoveryGivenUpAfterTheSessionThatCarriedTheStartClosedAsksAgainFromWhereItAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(10 * time.Second)
	tr := f.m.byID[live]
	expect(t, tr.everRecovered, true, "the producer has recovered")
	f.lost(1)
	f.runWithAlives(70 * time.Minute)
	f.m.rewind(live, f.now().Add(-4*time.Hour), f.stamp())
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	first := f.lastSnapshot(live)
	expect(t, tr.rewind != nil && tr.rewind.seq <= tr.active.covers, true, "the recovery covers the rewind")
	expect(t, first.after.After(tr.rewind.from), true, "the recovery is clamped to the window")
	f.accept(first)
	f.close(1)
	f.advance(25 * time.Second)
	expect(t, tr.active == nil, true, "given up")
	f.alive(live)
	again := f.lastSnapshot(live)
	expect(t, again.requestID != first.requestID, true, "asked for again")
	expectTime(t, again.after, first.after, "from where the given-up recovery asked")
}
