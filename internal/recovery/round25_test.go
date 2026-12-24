package recovery

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A start past maxStarts costs a middle one, never the earliest: the earliest is the lower
// boundary of what a recovery that asks again reaches back to.
func TestRound25_TheBoundedStartsKeepTheEarliestAndTheLatest(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, zero := range []bool{false, true} {
		var ss starts
		if zero {
			ss = ss.with(time.Time{})
		}
		for i := range maxStarts + 3 {
			ss = ss.with(base.Add(time.Duration(i) * time.Minute))
		}
		if len(ss) != maxStarts || zero != ss.fullSnapshot() {
			t.Fatalf("zero %v: starts %v", zero, ss)
		}
		if at, ok := ss.earliestTimed(); !ok || !at.Equal(base) {
			t.Errorf("zero %v: the earliest timed start is %s (%v), want %s", zero, fmtTime(at), ok, fmtTime(base))
		}
		if last := ss[len(ss)-1]; !last.Equal(base.Add(time.Duration(maxStarts+2) * time.Minute)) {
			t.Errorf("zero %v: the latest start is %s", zero, fmtTime(last))
		}
	}
}

// The earliest start that a lane owes after its record was evicted is still the lower boundary
// of the recovery that a later loss asks for, when the records still held fill the bound.
func TestRound25_AnOwedStartBelowFullRecordsStillDrivesTheRequest(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.advance(10 * time.Second)
	f.alive(live)
	tr := f.m.byID[live]
	first := f.now().Add(-9 * time.Minute)
	f.m.remember(tr, ended{requestID: 100, seq: 100, retry: retryRange{after: first}, undelivered: map[uuid.UUID]bool{sid(1): true}})
	for i := 1; i <= endedRemembered; i++ {
		at := first.Add(time.Duration(i) * time.Minute)
		f.m.remember(tr, ended{requestID: 100 + i, seq: uint64(100 + i), retry: retryRange{after: at}, undelivered: map[uuid.UUID]bool{sid(1): true}})
	}
	if l := laneOf(f, 1, live); len(l.owed) != 1 || !l.owed[0].Equal(first) {
		t.Fatalf("setup: owed %v, want the evicted start %s", l.owed, fmtTime(first))
	}
	f.advance(30 * time.Second)
	f.alive(live)
	f.live(1, live, 0)
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Second)
	f.alive(live)
	f.m.tick()
	r := f.lastSnapshot(live)
	if r.after.IsZero() || r.after.After(first) {
		t.Errorf("the request starts %s, after the oldest outstanding start %s", fmtTime(r.after), fmtTime(first))
	}
	if got, ok := f.resume(live); !ok || got.After(first) {
		t.Errorf("the point published is %s (%v), after the oldest outstanding start %s", fmtTime(got), ok, fmtTime(first))
	}
}

// The start dropped is the one whose loss skips the least: the closest before the next.
func TestRound25_TheBoundedStartsDropTheOneClosestToTheNext(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var ss starts
	for _, m := range []int{0, 10, 20, 30, 40, 50, 60, 70, 71} {
		ss = ss.with(base.Add(time.Duration(m) * time.Minute))
	}
	if len(ss) != maxStarts || slices.Contains(ss, base.Add(70*time.Minute)) || !slices.Contains(ss, base.Add(71*time.Minute)) ||
		!slices.Contains(ss, base) {
		t.Errorf("starts %v: want the one at 70 minutes dropped", ss)
	}
	ss = nil
	for _, m := range []int{0, 10, 11, 30, 40, 50, 60, 70, 80} {
		ss = ss.with(base.Add(time.Duration(m) * time.Minute))
	}
	if len(ss) != maxStarts || slices.Contains(ss, base.Add(10*time.Minute)) || !slices.Contains(ss, base) {
		t.Errorf("starts %v: want the one at 10 minutes dropped, the earliest kept", ss)
	}
}

// Two alives of a producer recorded in the reverse order of their receipts: the offset a take
// reads is that of the one received last, not of the one recorded last.
func TestRound25_OffsetBeforeIsByReceiptNotByTheOrderTheAlivesWereRecorded(t *testing.T) {
	var c farClocks
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(sec int) Stamp {
		return NewStamp(base.Add(time.Duration(sec)*time.Second), time.Duration(sec)*time.Second)
	}
	c.clock(1, at(20).Wall(), at(20))
	c.clock(1, at(10).Wall().Add(-10*time.Second), at(10))
	if o, ok := c.offsetBefore(1, at(25)); !ok || o.offset != 0 {
		t.Errorf("take at 25 s: offset %v known %v, want the on-time alive received at 20 s (0)", o.offset, ok)
	}
	if o, ok := c.offsetBefore(1, at(15)); !ok || o.offset != 10*time.Second {
		t.Errorf("take at 15 s: offset %v known %v, want the delayed alive received at 10 s (10 s)", o.offset, ok)
	}
	// the bound drops the oldest receipts, not the first recorded
	var d farClocks
	d.clock(1, at(300).Wall(), at(300))
	for i := range maxRecentOffsets + 2 {
		d.clock(1, at(100+i).Wall().Add(-time.Second), at(100+i))
	}
	if o, ok := d.offsetBefore(1, at(310)); !ok || o.offset != 0 {
		t.Errorf("after the bound: offset %v known %v, want the latest receipt's 0", o.offset, ok)
	}
}

// A timed first recovery from the seed is reseeded to a later client start while in flight, and
// the lane, late meanwhile, is on time again before the recovery completes: the lateness asks for
// the seed's recovery again on its own account (the queue may have dropped its replay), so the
// completion does not take that start off the follow-up's request.
func TestRound25_ACompletionKeepsTheReseededStartALateLaneNeedsOnItsOwn(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-30 * time.Minute)
	f.cat.from[pre] = seed
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	first := f.lastSnapshot(pre)
	later := f.now().Add(-10 * time.Minute)
	f.m.rewind(pre, later, f.stamp())
	tr := f.m.byID[pre]
	l := laneOf(f, 1, pre)
	if l.gap == nil || l.gap.reseededBy == nil {
		t.Fatalf("setup: the gap is not reseeded: %+v", l.gap)
	}
	l.lateSet, l.lateFrom, l.genuine = true, f.now().Add(-time.Minute), true
	f.m.lateAgain(tr, l, f.m.mono())
	f.accept(first)
	n := len(f.snapshots(pre))
	f.snapshotComplete(1, pre, first.requestID)
	if len(f.snapshots(pre)) <= n {
		t.Fatalf("no follow-up request was issued (%d requests)", len(f.snapshots(pre)))
	}
	if second := f.lastSnapshot(pre); second.after.After(seed) {
		t.Errorf("the follow-up starts %s, after the seed %s the late lane asks for again", fmtTime(second.after), fmtTime(seed))
	}
	if p, ok := f.resume(pre); !ok || p.After(seed) {
		t.Errorf("the resume point is %s (%v), after the seed %s", fmtTime(p), ok, fmtTime(seed))
	}
}

// The completion comes before the late lane, on time again, is judged so: its marker is handled
// ahead of a tick. The start the reseed replaced is the lane's to repeat then, also when the late
// delivery was taken before the completion and is handled after it.
func TestRound25_ACompletionHandsTheReseededStartToALateLane(t *testing.T) {
	for _, handledAfter := range []bool{false, true} {
		t.Run(fmt.Sprintf("handled after %v", handledAfter), func(t *testing.T) {
			f := newFeed(t)
			seed := f.now().Add(-30 * time.Minute)
			f.cat.from[pre] = seed
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			first := f.lastSnapshot(pre)
			f.m.rewind(pre, f.now().Add(-10*time.Minute), f.stamp())
			l := laneOf(f, 1, pre)
			if l.gap == nil || l.gap.reseededBy == nil {
				t.Fatalf("setup: the gap is not reseeded: %+v", l.gap)
			}
			f.advance(time.Second)
			behind, taken := f.now().Add(-40*time.Second), f.stamp()
			late := func() { f.m.processed(sid(1), f.gen(1), pre, behind, behind, taken, 0) }
			f.accept(first)
			if handledAfter {
				f.advance(10 * time.Millisecond)
				f.snapshotComplete(1, pre, first.requestID)
				late()
			} else {
				late()
				f.snapshotComplete(1, pre, first.requestID)
			}
			if !l.lateSet || !l.repeat.set || !l.repeat.at.Equal(seed) {
				t.Fatalf("late %v, the start to repeat is %+v, want %s", l.lateSet, l.repeat, fmtTime(seed))
			}
			if p, ok := f.resume(pre); !ok || p.After(seed) {
				t.Errorf("the resume point is %s (%v), after %s", fmtTime(p), ok, fmtTime(seed))
			}
		})
	}
}

// The same for a session whose queue is lost after it saw the marker, while another session has
// yet to: the loss asks for the recovery's start on its own account, and the completion, when the
// other session's marker comes, leaves it.
func TestRound25_ACompletionKeepsTheReseededStartALostQueueNeedsOnItsOwn(t *testing.T) {
	f := newFeed(t)
	seed := f.now().Add(-30 * time.Minute)
	f.cat.from[pre] = seed
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	first := f.lastSnapshot(pre)
	f.m.rewind(pre, f.now().Add(-10*time.Minute), f.stamp())
	f.accept(first)
	f.snapshotComplete(2, pre, first.requestID)
	f.lost(2)
	tr := f.m.byID[pre]
	if tr.active == nil || tr.active.requestID != first.requestID {
		t.Fatal("setup: the recovery ended with the queue")
	}
	if g := laneOf(f, 2, pre).gap; g == nil || g.reseededBy != nil {
		t.Fatalf("setup: the lost queue's gap %+v keeps the reseed marker", g)
	}
	f.reopened(2)
	n := len(f.snapshots(pre))
	f.snapshotComplete(1, pre, first.requestID)
	for i := 0; i < 20 && len(f.snapshots(pre)) == n; i++ {
		f.advance(5 * time.Second)
		f.alive(pre)
		f.m.tick()
	}
	if len(f.snapshots(pre)) == n {
		t.Fatal("no follow-up request was issued")
	}
	if second := f.lastSnapshot(pre); second.after.After(seed) {
		t.Errorf("the follow-up starts %s, after the seed %s the lost queue asks for again", fmtTime(second.after), fmtTime(seed))
	}
}

// A gap that asks again for the start the reseed replaced, whatever the way, is not reseeded any
// more: the marker that takes the start off at the completion goes.
func TestRound25_AGapThatAsksForTheReseededStartOnItsOwnIsNotReseeded(t *testing.T) {
	a := &active{after: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	other := a.after.Add(time.Minute)
	g := &gap{reseededBy: a}
	g.addAsked(starts{other})
	if g.reseededBy != a {
		t.Error("another start took the reseed marker off")
	}
	g.addAsked(starts{other, a.after})
	if g.reseededBy != nil || len(g.asked) != 2 {
		t.Errorf("the start the reseed replaced, asked for again: reseededBy %v asked %v", g.reseededBy, g.asked)
	}
}

func reseededFirstRecovery(t *testing.T) (*feed, *track, *lane, snapshotRequest, time.Time) {
	t.Helper()
	f := newFeed(t)
	seed := f.now().Add(-30 * time.Minute)
	f.cat.from[pre] = seed
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	first := f.lastSnapshot(pre)
	f.m.rewind(pre, f.now().Add(-10*time.Minute), f.stamp())
	l := laneOf(f, 1, pre)
	if l.gap == nil || l.gap.reseededBy == nil || l.gap.reseededBy.after != seed && !l.gap.reseededBy.after.Equal(seed) {
		t.Fatalf("setup: the gap is not reseeded from the seed: %+v", l.gap)
	}
	return f, f.m.byID[pre], l, first, seed
}

// A recovery a session dropped that started where the reseeded one did asks for that start on its
// own account.
func TestRound25_ADroppedRecoveryOfTheReseededStartTakesTheMarkerOff(t *testing.T) {
	f, _, l, _, seed := reseededFirstRecovery(t)
	f.m.retryWhatWasDropped(l, retryRange{after: seed, from: seed})
	if l.gap.reseededBy != nil {
		t.Error("the gap is still reseeded after it asked for the start again")
	}
}

// The same for the producer enabled again with a genuine late lane.
func TestRound25_AnEnableAgainOverAReseededRecoveryTakesTheMarkerOff(t *testing.T) {
	f, tr, l, _, _ := reseededFirstRecovery(t)
	l.lateSet, l.lateFrom, l.genuine = true, f.now().Add(-time.Minute), true
	f.m.enabledAgain(tr)
	if l.gap.reseededBy != nil {
		t.Error("the gap is still reseeded after the enable asked for the start again")
	}
}
