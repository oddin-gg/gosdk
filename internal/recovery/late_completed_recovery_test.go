package recovery

import (
	"errors"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// countFullSnapshots is how many full snapshots of the producer have been asked for.
func countFullSnapshots(f *feed, p int) int {
	n := 0
	for _, s := range f.snapshots(p) {
		if s.after.IsZero() {
			n++
		}
	}
	return n
}

// waitForNewRequest runs on with alives until a request of the producer other than prev goes out.
func waitForNewRequest(t *testing.T, f *feed, p int, prev snapshotRequest) snapshotRequest {
	t.Helper()
	for i := 0; i < 120; i++ {
		f.advance(time.Second)
		f.alive(pre)
		f.alive(live)
		if r := f.lastSnapshot(p); r.requestID != prev.requestID {
			return r
		}
	}
	t.Fatalf("no request after %d", prev.requestID)
	return snapshotRequest{}
}

// TestLateCompleted_FullSnapshotNotRepeatedAtEveryLateCompletion: a lane late at the completion
// of a full snapshot is not asked for another one; the starts that follow are timed and move on.
func TestLateCompleted_FullSnapshotNotRepeatedAtEveryLateCompletion(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	if !first.after.IsZero() {
		t.Fatalf("setup: the first request is a start %s", fmtTime(first.after))
	}
	l := f.m.session(sid(1)).lane(pre)
	f.advance(time.Second)
	f.live(1, pre, 40*time.Second)
	if !l.lateSet {
		t.Fatal("setup: the lane is not late")
	}
	f.complete(first, 1)
	if l.lateAsked.fullSnapshot() {
		t.Fatalf("the completed full snapshot is kept in the late start: %v", l.lateAsked)
	}
	starts := make([]time.Time, 0, 6)
	for round := range 6 {
		n := len(f.snapshots(pre))
		if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
			t.Fatalf("round %d: no request once the lane is on time again", round)
		}
		next := f.lastSnapshot(pre)
		if next.after.IsZero() {
			t.Fatalf("round %d: request %d is a full snapshot", round, next.requestID)
		}
		if len(starts) > 0 && next.after.Before(starts[len(starts)-1]) {
			t.Fatalf("round %d: start %s went back before %s", round, fmtTime(next.after), fmtTime(starts[len(starts)-1]))
		}
		starts = append(starts, next.after)
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatalf("round %d: the lane is not late", round)
		}
		f.complete(next, 1)
		if l.lateAsked.fullSnapshot() {
			t.Fatalf("round %d: a full snapshot is kept in the late start", round)
		}
	}
	expect(t, countFullSnapshots(f, pre), 1, "full snapshots asked for")
	if !starts[len(starts)-1].After(starts[0]) {
		t.Fatalf("the starts did not move on: %v", starts)
	}
}

// TestLateCompleted_QuietLaneAfterEachCompletionAsksOnlyTimedStarts: a lane that takes nothing
// for 120 s after each completion, found late by the clock, is asked only timed starts that move
// on, first after a full snapshot and then after timed ones.
func TestLateCompleted_QuietLaneAfterEachCompletionAsksOnlyTimedStarts(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	if !first.after.IsZero() {
		t.Fatalf("setup: the first request is a start %s", fmtTime(first.after))
	}
	l := f.m.session(sid(1)).lane(pre)
	f.live(1, pre, 0) // the lane has taken something, so a silence is quiet
	f.advance(time.Second)
	f.complete(first, 1)
	starts := make([]time.Time, 0, 6)
	for round := range 6 {
		// a stall of 120 s with only alives after the completion
		for range 12 {
			f.advance(10 * time.Second)
			f.alive(pre)
			f.alive(live)
			f.m.tick()
		}
		if !l.lateSet {
			t.Fatalf("round %d: the quiet lane is not late", round)
		}
		n := len(f.snapshots(pre))
		got := false
		for i := 0; i < 600; i++ {
			f.advance(time.Second)
			if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
				f.alive(pre)
				f.alive(live)
				f.sessionAlive(1, pre)
				f.sessionAlive(1, live)
			}
			f.live(1, pre, 0)
			f.m.tick()
			if len(f.snapshots(pre)) > n {
				got = true
				break
			}
		}
		if !got {
			t.Fatalf("round %d: no request once the lane is on time again", round)
		}
		next := f.lastSnapshot(pre)
		if next.after.IsZero() {
			t.Fatalf("round %d: request %d is a full snapshot", round, next.requestID)
		}
		if len(starts) > 0 && !next.after.After(starts[len(starts)-1]) {
			t.Fatalf("round %d: start %s did not move past %s", round, fmtTime(next.after), fmtTime(starts[len(starts)-1]))
		}
		starts = append(starts, next.after)
		f.complete(next, 1)
	}
	expect(t, countFullSnapshots(f, pre), 1, "full snapshots asked for")
	if !starts[len(starts)-1].After(starts[0]) {
		t.Fatalf("the starts did not move on: %v", starts)
	}
}

// TestLateCompleted_LateAndOnTimeAgainDuringEachRecoveryOfTheLaneGap: a lane late and on time
// again while the recovery of its own gap is in flight, cold or timed after a lost queue: one
// full snapshot, the first timed start asked at most twice, later starts after it, and the
// producer up once the session stays on time.
func TestLateCompleted_LateAndOnTimeAgainDuringEachRecoveryOfTheLaneGap(t *testing.T) {
	for _, cold := range []bool{true, false} {
		name := "timed"
		if cold {
			name = "cold"
		}
		t.Run(name, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), statefulWindow)
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			f.alive(live)
			l := f.m.session(sid(1)).lane(pre)
			f.complete(f.lastSnapshot(live), 1)
			if !cold {
				f.complete(f.lastSnapshot(pre), 1)
				f.bothTake(60, -1, nil)
				f.lost(1)
				f.reopened(1)
				f.alive(pre)
				f.alive(live)
				f.complete(f.lastSnapshot(live), 1)
			}
			starts := make([]time.Time, 0, 6)
			for round := range 6 {
				p := f.lastSnapshot(pre)
				if round == 0 {
					if p.after.IsZero() != cold {
						t.Fatalf("round %d: request %d starts %s, want full snapshot %v", round, p.requestID, fmtTime(p.after), cold)
					}
				} else if p.after.IsZero() {
					t.Fatalf("round %d: request %d is a full snapshot", round, p.requestID)
				}
				f.accept(p)
				f.advance(time.Second)
				f.live(1, pre, 40*time.Second)
				if !l.lateSet {
					t.Fatalf("round %d: the lane is not late", round)
				}
				f.bothTake(150, -1, nil)
				n := len(f.snapshots(pre))
				f.complete(p, 1)
				if len(f.snapshots(pre)) == n {
					if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
						t.Fatalf("round %d: no request after the completion", round)
					}
				}
				next := f.lastSnapshot(pre)
				if next.after.IsZero() {
					t.Fatalf("round %d: request %d is a full snapshot", round, next.requestID)
				}
				starts = append(starts, next.after)
			}
			expect(t, countFullSnapshots(f, pre), 1, "full snapshots asked for")
			x := starts[0]
			askedX := 0
			for _, s := range f.snapshots(pre) {
				if !s.after.IsZero() && s.after.Equal(x) {
					askedX++
				}
			}
			want := 2
			if cold {
				// the gap from x is one that lateness alone opened: it hands on nothing
				want = 1
			}
			if askedX != want {
				t.Fatalf("the first timed start %s was asked %d times, want %d", fmtTime(x), askedX, want)
			}
			moved := false
			for _, s := range starts {
				if s.After(x) {
					moved = true
				}
			}
			if !moved {
				t.Fatalf("the starts never moved past %s: %v", fmtTime(x), starts)
			}
			for i := 0; i < 600; i++ {
				if f.inFlight(pre) != 0 {
					f.complete(f.lastSnapshot(pre), 1)
				}
				f.bothTake(1, -1, nil)
				if !f.isDown(pre) && f.inFlight(pre) == 0 {
					break
				}
			}
			expect(t, f.isDown(pre), false, "the producer is up once the session stays on time")
		})
	}
}

// TestLateCompleted_ColdFirstTakeLateAsksOneFullSnapshot: a cold lane whose first take is late,
// handled before the full snapshot completes or after it, asks one full snapshot only and turns
// the late start into the completed snapshot's asOf.
func TestLateCompleted_ColdFirstTakeLateAsksOneFullSnapshot(t *testing.T) {
	for _, how := range []string{"before", "after"} {
		t.Run(how, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), statefulWindow)
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			f.alive(live)
			first := f.lastSnapshot(pre)
			if !first.after.IsZero() {
				t.Fatalf("setup: the first request is a start %s", fmtTime(first.after))
			}
			asOf := f.m.byID[pre].active.asOf
			l := f.m.session(sid(1)).lane(pre)
			if how == "before" {
				f.advance(time.Second)
				f.live(1, pre, 40*time.Second)
				if !l.lateSet {
					t.Fatal("setup: the lane is not late")
				}
				f.complete(first, 1)
			} else {
				taken := f.stamp()
				at := f.now().Add(-40 * time.Second)
				f.advance(time.Second)
				f.complete(first, 1)
				f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
				if !l.lateSet {
					t.Fatal("setup: the late take handled after the completion did not set the late start")
				}
			}
			if !l.lateFrom.Equal(asOf) {
				t.Fatalf("the late start is %s, want the completed snapshot's asOf %s", fmtTime(l.lateFrom), fmtTime(asOf))
			}
			if l.lateAsked.fullSnapshot() || l.repeat.set {
				t.Fatalf("the lane holds a zero or a repeat after the full snapshot: lateAsked %v repeat %+v", l.lateAsked, l.repeat)
			}
			expect(t, countFullSnapshots(f, pre), 1, "full snapshots asked for")
			n := len(f.snapshots(pre))
			if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
				t.Fatal("no request once the lane is on time again")
			}
			next := f.lastSnapshot(pre)
			if next.after.IsZero() {
				t.Fatalf("the request after is a full snapshot, want a timed start")
			}
			expect(t, countFullSnapshots(f, pre), 1, "full snapshots asked for after the next request")
		})
	}
}

// TestLateCompleted_EachEndAndLoss: each way a recovery ends or a queue is lost while a lane is
// late leaves the starts of the recoveries that did not reach the lane to be asked again, and
// hands on the start to repeat of a completed one once.
func TestLateCompleted_EachEndAndLoss(t *testing.T) {
	t.Run("refused timed out or given up while late keeps the start", func(t *testing.T) {
		for _, how := range []string{"refused", "timed out", "given up"} {
			f, p := lateOverAFullInFlight(t)
			l := f.m.session(sid(2)).lane(pre)
			switch how {
			case "refused":
				f.refuse(p)
			case "timed out":
				f.accept(p)
				f.advance(f.m.settings.snapshotCompleteTimeout + time.Second)
			case "given up":
				f.accept(p)
				f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
			}
			if !l.lateSet || !l.lateAsked.fullSnapshot() {
				t.Fatalf("%s: the late start does not keep the full snapshot: late %v lateAsked %v", how, l.lateSet, l.lateAsked)
			}
			if l.repeat.set {
				t.Fatalf("%s: an unfinished recovery set a repeat: %+v", how, l.repeat)
			}
		}
	})

	t.Run("refused retry from the same start completes late and repeats once", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		first := f.lastSnapshot(pre)
		x := first.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		f.refuse(first)
		retry := waitForNewRequest(t, f, pre, first)
		if !retry.after.Equal(x) {
			t.Fatalf("setup: the retry is %d, a start %s, want the same start %s", retry.requestID, fmtTime(retry.after), fmtTime(x))
		}
		l := f.m.session(sid(1)).lane(pre)
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		f.complete(retry, 1)
		if containsTime(l.lateAsked, x) {
			t.Fatalf("the completion did not settle the start %s from the late start: %v", fmtTime(x), l.lateAsked)
		}
		if !l.repeat.set || !l.repeat.at.Equal(x) {
			t.Fatalf("the completion did not hand on the start %s: %+v", fmtTime(x), l.repeat)
		}
		n := len(f.snapshots(pre))
		if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
			t.Fatal("no request once the lane is on time again")
		}
		next := f.lastSnapshot(pre)
		if !next.after.Equal(x) {
			t.Fatalf("the retry after the completion starts %s, want the repeated start %s", fmtTime(next.after), fmtTime(x))
		}
	})

	t.Run("queue lost after the marker before any take asks a full snapshot", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		first := f.lastSnapshot(pre)
		f.complete(first, 1)
		l := f.m.session(sid(1)).lane(pre)
		if l.taken {
			t.Fatal("setup: the lane took something")
		}
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		next := f.lastSnapshot(pre)
		if next.requestID == first.requestID || !next.after.IsZero() {
			t.Fatalf("the request after the loss is %d, a start %s, want a full snapshot", next.requestID, fmtTime(next.after))
		}
	})

	t.Run("queue lost while late takes the late start and the repeat", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		first := f.lastSnapshot(pre)
		x := first.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		f.runWithAlives(30 * time.Second)
		f.live(1, pre, 40*time.Second)
		l := f.m.session(sid(1)).lane(pre)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		late := l.lateFrom
		if !late.After(x) {
			t.Fatalf("setup: the late start %s is not after the recovery's start %s", fmtTime(late), fmtTime(x))
		}
		f.complete(first, 1)
		if !l.repeat.set || !l.repeat.at.Equal(x) {
			t.Fatalf("setup: the completion did not hand on %s: %+v", fmtTime(x), l.repeat)
		}
		f.advance(time.Second)
		f.live(1, pre, 0)
		f.lost(1)
		if l.gap == nil || !l.gap.from.Equal(late) {
			t.Fatalf("the loss gap starts at %+v, want the late start %s", l.gap, fmtTime(late))
		}
		if !l.gap.repeat.set || !l.gap.repeat.at.Equal(x) {
			t.Fatalf("the loss gap's repeat is %+v, want %s", l.gap.repeat, fmtTime(x))
		}
		if l.repeat.set || l.lateSet {
			t.Fatalf("the lane kept its late state after the loss: late %v repeat %+v", l.lateSet, l.repeat)
		}
		f.reopened(1)
		f.alive(pre)
		second := f.lastSnapshot(pre)
		if second.requestID == first.requestID || !second.after.Equal(x) {
			t.Fatalf("the recovery after the loss is %d, a start %s, want the repeated start %s", second.requestID, fmtTime(second.after), fmtTime(x))
		}
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late again")
		}
		if !l.checkpoint.After(late) {
			t.Fatalf("setup: the checkpoint %s is not past the loss gap's start %s", fmtTime(l.checkpoint), fmtTime(late))
		}
		f.complete(second, 1)
		if !l.repeat.set || !l.repeat.at.Equal(late) {
			t.Fatalf("the repeat is %+v, want the loss gap's own start %s", l.repeat, fmtTime(late))
		}
		if l.repeat.at.Equal(x) {
			t.Fatalf("the repeat kept the older start %s", fmtTime(x))
		}
		f.live(1, pre, 0)
		f.advance(10 * time.Millisecond)
		next := f.lastSnapshot(pre)
		if next.requestID == second.requestID {
			t.Fatal("no request after the completion")
		}
		if !next.after.Equal(late) {
			t.Fatalf("the next request starts %s, want the loss gap's own start %s", fmtTime(next.after), fmtTime(late))
		}
	})

	t.Run("net reset made takes the repeat and cancelled keeps it", func(t *testing.T) {
		for _, made := range []bool{true, false} {
			f := upNetWithWindow(t, 60)
			f.runFor(40 * time.Minute)
			l := f.m.session(sid(1)).lane(pre)
			edge, _ := f.m.windowStart(f.m.byID[pre])
			late := edge.Add(40 * time.Minute)
			rep := late.Add(-time.Minute)
			l.lateSet, l.lateFrom, l.genuine = true, late, true
			l.repeat = repeatStart{at: rep, set: true}
			before := f.calls()
			if f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)) <= 0 {
				t.Fatal("no request of the net's")
			}
			if l.gap == nil || !l.gap.pendingReset || !l.gap.repeat.set || !l.gap.repeat.at.Equal(rep) {
				t.Fatalf("made %v: the net's gap does not take the repeat: %+v", made, l.gap)
			}
			if !l.repeat.set || !l.repeat.at.Equal(rep) {
				t.Fatalf("made %v: the lane lost its repeat before the reset: %+v", made, l.repeat)
			}
			if made {
				f.accept(f.lastSnapshot(pre))
				f.accept(f.lastSnapshot(live))
				expectSessions(t, f.resetSessions(), []int{1}, "resets")
				if l.repeat.set {
					t.Fatalf("the lane kept its repeat after the reset: %+v", l.repeat)
				}
				if l.gap == nil || !l.gap.repeat.set || !l.gap.repeat.at.Equal(rep) {
					t.Fatalf("the reset's gap does not hold the repeat: %+v", l.gap)
				}
			} else {
				f.refuse(f.lastSnapshot(pre))
				if !l.repeat.set || !l.repeat.at.Equal(rep) {
					t.Fatalf("the lane lost its repeat when the reset was cancelled: %+v", l.repeat)
				}
			}
		}
	})

	t.Run("disable and enable while late takes the repeat", func(t *testing.T) {
		f, clamped := clampedThenQuiet(t)
		l := laneOf(f, 1, live)
		if !l.repeat.set || !l.repeat.at.Equal(clamped.after) {
			t.Fatalf("setup: the late lane does not repeat %s: %+v", fmtTime(clamped.after), l.repeat)
		}
		f.cat.setDisabled(live, true)
		f.advance(time.Second)
		f.withAlivesOf(10*time.Second, pre)
		f.cat.setDisabled(live, false)
		f.advance(time.Second)
		if l.gap == nil || !l.gap.fromLate || !l.gap.repeat.set || !l.gap.repeat.at.Equal(clamped.after) {
			t.Fatalf("the enable's gap does not take the repeat %s: %+v", fmtTime(clamped.after), l.gap)
		}
		if l.repeat.set {
			t.Fatalf("the lane kept its repeat after the enable: %+v", l.repeat)
		}
	})

	t.Run("late and on time again within one recovery settles the mark either way", func(t *testing.T) {
		for _, completed := range []bool{true, false} {
			f, p := lateOverAFullInFlight(t)
			catchUp(t, f, p)
			l := f.m.session(sid(2)).lane(pre)
			tr := f.m.byID[pre]
			if l.gap == nil || l.gap.lateOver != tr.active || !l.gap.asked.fullSnapshot() {
				t.Fatalf("completed %v: the late start's gap is %+v, want the mark and the zero", completed, l.gap)
			}
			if completed {
				f.complete(p, 1, 2)
				if l.gap == nil || l.gap.lateOver != nil || l.gap.asked.fullSnapshot() {
					t.Fatalf("the completion left the mark or the zero: %+v", l.gap)
				}
			} else {
				f.refuse(p)
				if l.gap == nil || l.gap.lateOver != nil || !l.gap.asked.fullSnapshot() {
					t.Fatalf("the refusal did not keep the zero or left the mark: %+v", l.gap)
				}
			}
		}
	})

	t.Run("a marked late start keeps the zero when the recovery ends with a marker seen", func(t *testing.T) {
		for _, how := range []string{"given up", "timed out"} {
			f, p := lateOverAFullInFlight(t)
			catchUp(t, f, p)
			l := f.m.session(sid(2)).lane(pre)
			if l.gap == nil || l.gap.lateOver != f.m.byID[pre].active || !l.gap.asked.fullSnapshot() {
				t.Fatalf("%s: setup: the late start's gap is %+v, want the mark and the zero", how, l.gap)
			}
			f.snapshotCompleteReceived(2, pre, p.requestID)
			switch how {
			case "given up":
				f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
				f.alive(pre)
			case "timed out":
				f.advance(f.m.settings.snapshotCompleteTimeout + time.Second)
				f.alive(pre)
			}
			if l.gap == nil || l.gap.lateOver != nil {
				t.Fatalf("%s: the end left the mark: %+v", how, l.gap)
			}
			if !l.gap.asked.fullSnapshot() {
				t.Fatalf("%s: the end dropped the zero: %+v", how, l.gap)
			}
			retry := f.lastSnapshot(pre)
			if retry.requestID == p.requestID || !retry.after.IsZero() {
				t.Fatalf("%s: the retry is %d, a start %s, want a full snapshot", how, retry.requestID, fmtTime(retry.after))
			}
		}
	})

	t.Run("completed without the marker leaves the late start's start", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		f.bothUp(1)
		f.advance(10 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		p := f.lastSnapshot(pre)
		if !p.after.IsZero() {
			t.Fatalf("setup: the request is a start %s, want a full snapshot", fmtTime(p.after))
		}
		f.open(2, all)
		l := f.m.session(sid(2)).lane(pre)
		f.advance(time.Second)
		f.live(2, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: session 2 is not late")
		}
		f.live(2, pre, 0)
		f.advance(10 * time.Millisecond)
		if l.gap == nil || l.gap.lateOver != f.m.byID[pre].active {
			t.Fatalf("setup: the late start's gap is %+v, want the mark", l.gap)
		}
		f.complete(p, 1)
		if l.gap == nil || l.gap.lateOver != nil {
			t.Fatalf("the completion left the mark: %+v", l.gap)
		}
		if !l.gap.asked.fullSnapshot() {
			t.Fatalf("the lane that did not see the marker lost the start: %v", l.gap.asked)
		}
	})

	t.Run("a full snapshot lost with the queue is settled by the next one", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		first := f.lastSnapshot(pre)
		if !first.after.IsZero() {
			t.Fatal("setup: the first request is not a full snapshot")
		}
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		second := f.lastSnapshot(pre)
		if second.requestID == first.requestID || !second.after.IsZero() {
			t.Fatalf("setup: the request after the loss is %d, a start %s, want a full snapshot", second.requestID, fmtTime(second.after))
		}
		asOf := f.m.byID[pre].active.asOf
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		l := f.m.session(sid(1)).lane(pre)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		f.complete(second, 1)
		if l.lateAsked.fullSnapshot() {
			t.Fatalf("the zero of the lost full snapshot is still kept: %v", l.lateAsked)
		}
		if !l.lateFrom.Equal(asOf) {
			t.Fatalf("the late start is %s, want the second snapshot's asOf %s", fmtTime(l.lateFrom), fmtTime(asOf))
		}
		if l.repeat.set {
			t.Fatalf("a full snapshot handed on a repeat: %+v", l.repeat)
		}
		expect(t, countFullSnapshots(f, pre), 2, "full snapshots asked for")
		n := len(f.snapshots(pre))
		if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
			t.Fatal("no request once the lane is on time again")
		}
		if next := f.lastSnapshot(pre); next.after.IsZero() {
			t.Fatal("the request after is a full snapshot, want a timed start")
		}
	})

	t.Run("timed completion late keeps an undelivered full snapshot owed", func(t *testing.T) {
		f, x, req := lanePastARecoveryStart(t)
		l := laneOf(f, 1, pre)
		l.owed = starts(nil).with(time.Time{})
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet || !l.lateAsked.fullSnapshot() {
			t.Fatalf("setup: late %v lateAsked %v, want the owed zero kept", l.lateSet, l.lateAsked)
		}
		f.complete(req, 1, 2)
		if !l.lateAsked.fullSnapshot() {
			t.Fatalf("the timed completion dropped the undelivered full snapshot: %v", l.lateAsked)
		}
		if !l.repeat.set || !l.repeat.at.Equal(x) {
			t.Fatalf("the timed completion did not hand on %s: %+v", fmtTime(x), l.repeat)
		}
	})

	t.Run("close keeps the start of the recovery in flight", func(t *testing.T) {
		f, _ := lateOverAFullInFlight(t)
		l := f.m.session(sid(2)).lane(pre)
		if l.lateAsked.fullSnapshot() {
			t.Fatalf("setup: the late start already holds the zero: %v", l.lateAsked)
		}
		f.m.beginClosing()
		f.m.quietLanesAtClose()
		f.m.settleAtClose()
		if !l.lateSet || !l.lateAsked.fullSnapshot() {
			t.Fatalf("the close did not keep the in-flight recovery's start: late %v lateAsked %v", l.lateSet, l.lateAsked)
		}
		if l.repeat.set {
			t.Fatalf("the close set a repeat: %+v", l.repeat)
		}
	})
}

// TestLateCompleted_QueueLostRightAfterAFullSnapshotAsksFullSnapshotAgain: a queue lost right
// after a completed full snapshot, before the lane took anything, asks a full snapshot again.
func TestLateCompleted_QueueLostRightAfterAFullSnapshotAsksFullSnapshotAgain(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	if !first.after.IsZero() {
		t.Fatal("setup: the first request is not a full snapshot")
	}
	f.complete(first, 1)
	prev := first
	for round := range 6 {
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		next := f.lastSnapshot(pre)
		if next.requestID == prev.requestID || !next.after.IsZero() {
			t.Fatalf("round %d: the request after the loss is %d, a start %s, want a full snapshot", round, next.requestID, fmtTime(next.after))
		}
		l := f.m.session(sid(1)).lane(pre)
		if l.taken {
			t.Fatalf("round %d: the lane took something", round)
		}
		f.complete(next, 1)
		prev = next
	}
	expect(t, countFullSnapshots(f, pre), 7, "full snapshots asked for")
}

// TestLateCompleted_RefusedFullSnapshot: a refused full snapshot asked again and completed late
// is not repeated; refused and never completed, it is asked again.
func TestLateCompleted_RefusedFullSnapshot(t *testing.T) {
	t.Run("retry completes late is not repeated", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		first := f.lastSnapshot(pre)
		if !first.after.IsZero() {
			t.Fatal("setup: the first request is not a full snapshot")
		}
		f.refuse(first)
		retry := waitForNewRequest(t, f, pre, first)
		if !retry.after.IsZero() {
			t.Fatalf("setup: the retry is %d, a start %s, want a full snapshot", retry.requestID, fmtTime(retry.after))
		}
		l := f.m.session(sid(1)).lane(pre)
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		f.complete(retry, 1)
		if l.lateAsked.fullSnapshot() {
			t.Fatalf("the completed retry is kept in the late start: %v", l.lateAsked)
		}
		expect(t, countFullSnapshots(f, pre), 2, "full snapshots asked for")
		starts := make([]time.Time, 0, 6)
		for round := range 6 {
			n := len(f.snapshots(pre))
			if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
				t.Fatalf("round %d: no request once the lane is on time again", round)
			}
			next := f.lastSnapshot(pre)
			if next.after.IsZero() {
				t.Fatalf("round %d: request %d is a full snapshot", round, next.requestID)
			}
			if len(starts) > 0 && next.after.Before(starts[len(starts)-1]) {
				t.Fatalf("round %d: start %s went back before %s", round, fmtTime(next.after), fmtTime(starts[len(starts)-1]))
			}
			starts = append(starts, next.after)
			f.advance(time.Second)
			f.live(1, pre, 40*time.Second)
			f.complete(next, 1)
		}
		expect(t, countFullSnapshots(f, pre), 2, "full snapshots asked for after the rounds")
		if !starts[len(starts)-1].After(starts[0]) {
			t.Fatalf("the starts did not move on: %v", starts)
		}
	})

	t.Run("refused and never completed is asked again", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		prev := f.lastSnapshot(pre)
		if !prev.after.IsZero() {
			t.Fatal("setup: the first request is not a full snapshot")
		}
		for round := range 6 {
			f.refuse(prev)
			next := waitForNewRequest(t, f, pre, prev)
			if !next.after.IsZero() {
				t.Fatalf("round %d: the request after the refusal is %d, a start %s, want a full snapshot", round, next.requestID, fmtTime(next.after))
			}
			prev = next
		}
	})
}

// TestLateCompleted_RepeatPathsAndReaders: the repeat goes through each path that moves a late
// start into a gap, comes back from a cancelled reset, and is read by each reader.
func TestLateCompleted_RepeatPathsAndReaders(t *testing.T) {
	t.Run("lateAgain", func(t *testing.T) {
		f, clamped := clampedThenQuiet(t)
		l := laneOf(f, 1, live)
		f.live(1, live, 0)
		f.advance(10 * time.Millisecond)
		if l.gap == nil || !l.gap.repeat.set || !l.gap.repeat.at.Equal(clamped.after) {
			t.Fatalf("the delay gap did not take the repeat %s: %+v", fmtTime(clamped.after), l.gap)
		}
		if l.repeat.set || l.lateSet {
			t.Fatalf("the lane kept its late state: late %v repeat %+v", l.lateSet, l.repeat)
		}
	})

	t.Run("enabledAgain", func(t *testing.T) {
		f, clamped := clampedThenQuiet(t)
		l := laneOf(f, 1, live)
		f.cat.setDisabled(live, true)
		f.advance(time.Second)
		f.withAlivesOf(10*time.Second, pre)
		f.cat.setDisabled(live, false)
		f.advance(time.Second)
		if l.gap == nil || !l.gap.fromLate || !l.gap.repeat.set || !l.gap.repeat.at.Equal(clamped.after) {
			t.Fatalf("the enable's gap did not take the repeat %s: %+v", fmtTime(clamped.after), l.gap)
		}
		if l.repeat.set {
			t.Fatalf("the lane kept its repeat: %+v", l.repeat)
		}
	})

	t.Run("loseLane", func(t *testing.T) {
		f, clamped := clampedThenQuiet(t)
		l := laneOf(f, 1, live)
		f.lost(1)
		if l.gap == nil || !l.gap.repeat.set || !l.gap.repeat.at.Equal(clamped.after) {
			t.Fatalf("the loss gap did not take the repeat %s: %+v", fmtTime(clamped.after), l.gap)
		}
		if l.repeat.set || l.lateSet {
			t.Fatalf("the lane kept its late state: late %v repeat %+v", l.lateSet, l.repeat)
		}
	})

	t.Run("trigger", func(t *testing.T) {
		f := upNetWithWindow(t, 60)
		f.runFor(40 * time.Minute)
		l := f.m.session(sid(1)).lane(pre)
		edge, _ := f.m.windowStart(f.m.byID[pre])
		late := edge.Add(40 * time.Minute)
		rep := late.Add(-time.Minute)
		l.lateSet, l.lateFrom, l.genuine = true, late, true
		l.repeat = repeatStart{at: rep, set: true}
		before := f.calls()
		if f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)) <= 0 {
			t.Fatal("no request of the net's")
		}
		if l.gap == nil || !l.gap.pendingReset || !l.gap.repeat.set || !l.gap.repeat.at.Equal(rep) {
			t.Fatalf("the net's gap did not take the repeat: %+v", l.gap)
		}
		if !l.repeat.set || !l.repeat.at.Equal(rep) {
			t.Fatalf("the lane did not keep its own repeat: %+v", l.repeat)
		}
	})

	t.Run("dropLateStart", func(t *testing.T) {
		f := upWith(t, all)
		l := laneOf(f, 1, pre)
		now := f.m.mono()
		l.lateSet, l.lateFrom, l.genuine = true, f.now(), false
		l.repeat = repeatStart{at: f.now().Add(-time.Second), set: true}
		l.taken, l.lastAt = true, now
		l.hasAge, l.age = true, 0
		l.sampledAt, l.lateAt = now, now
		f.alive(pre)
		f.m.tick()
		if l.lateSet || l.repeat.set {
			t.Fatalf("the non-genuine late start was not dropped: late %v repeat %+v", l.lateSet, l.repeat)
		}
	})

	t.Run("repeatFor skips a gap the recovery did not cover", func(t *testing.T) {
		f, x, req := lanePastARecoveryStart(t)
		l := laneOf(f, 1, pre)
		earlier := x.Add(-time.Minute)
		f.m.gapSeq++
		l.gap = &gap{from: earlier, seq: f.m.gapSeq}
		l.lateSet, l.lateFrom, l.hasAge = true, earlier, false
		f.complete(req, 1, 2)
		if !l.repeat.set || !l.repeat.at.Equal(x) {
			t.Fatalf("the repeat is %+v, want the covered gap's start %s", l.repeat, fmtTime(x))
		}
	})

	t.Run("a completed full snapshot hands on no repeat", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		l := laneOf(f, 1, pre)
		from := f.now().Add(-time.Minute)
		f.m.gapSeq++
		l.gap = &gap{from: from, seq: f.m.gapSeq, asked: starts(nil).with(time.Time{})}
		f.alive(pre)
		p := f.lastSnapshot(pre)
		if !p.after.IsZero() {
			t.Fatalf("setup: the request is a start %s, want a full snapshot", fmtTime(p.after))
		}
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		f.complete(p, 1)
		if l.repeat.set {
			t.Fatalf("the full snapshot handed on a repeat: %+v", l.repeat)
		}
		if len(l.jumps) == 0 || l.jumps[len(l.jumps)-1].repeat.set {
			t.Fatalf("the full snapshot's jump handed on a repeat: %+v", l.jumps)
		}
	})

	t.Run("enable while late marks the start of the recovery in flight", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.bothUp(1, 2)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		a := f.lastSnapshot(pre)
		x := a.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		f.advance(time.Second)
		f.live(2, pre, 40*time.Second)
		l := f.m.session(sid(2)).lane(pre)
		if !l.lateSet || !l.genuine {
			t.Fatal("setup: the lane is not genuinely late")
		}
		f.cat.setDisabled(pre, true)
		f.advance(time.Second)
		f.cat.setDisabled(pre, false)
		f.advance(time.Second)
		if l.gap == nil || l.gap.lateOver != f.m.byID[pre].active || !containsTime(l.gap.asked, x) {
			t.Fatalf("the enable's gap is %+v, want the mark and the start %s", l.gap, fmtTime(x))
		}
		f.advance(time.Second)
		f.live(2, pre, 40*time.Second)
		if !l.lateSet || !l.genuine {
			t.Fatal("setup: the lane is not genuinely late again")
		}
		f.cat.setDisabled(pre, true)
		f.advance(time.Second)
		f.cat.setDisabled(pre, false)
		f.advance(time.Second)
		if l.gap == nil || l.gap.lateOver != f.m.byID[pre].active {
			t.Fatalf("the second enable lost the mark: %+v", l.gap)
		}
		f.complete(a, 1, 2)
		if l.gap == nil || l.gap.lateOver != nil {
			t.Fatalf("the completion left the mark: %+v", l.gap)
		}
		if containsTime(l.gap.asked, x) {
			t.Fatalf("the completion left the start %s in the gap's asked: %v", fmtTime(x), l.gap.asked)
		}
	})

	t.Run("enable keeps a start already in the gap's asked", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		first := f.lastSnapshot(pre)
		x := first.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		f.m.failed(f.m.byID[pre], f.m.byID[pre].active, f.m.mono(), "test", endedTimedOut)
		a := waitForNewRequest(t, f, pre, first)
		if !a.after.Equal(x) {
			t.Fatalf("setup: the retry starts %s, want %s", fmtTime(a.after), fmtTime(x))
		}
		l := laneOf(f, 1, pre)
		if l.gap == nil || !containsTime(l.gap.asked, x) {
			t.Fatalf("setup: the loss gap is %+v, want the start %s", l.gap, fmtTime(x))
		}
		f.advance(time.Second)
		f.live(1, pre, 40*time.Second)
		if !l.lateSet || !l.genuine {
			t.Fatal("setup: the lane is not genuinely late")
		}
		f.cat.setDisabled(pre, true)
		f.advance(time.Second)
		f.cat.setDisabled(pre, false)
		f.advance(time.Second)
		if l.gap == nil || l.gap.lateOver != nil {
			t.Fatalf("the enable marked a start already in the gap's asked: %+v", l.gap)
		}
		f.complete(a, 1)
		if l.gap == nil || !containsTime(l.gap.asked, x) {
			t.Fatalf("the completion dropped the start %s: %+v", fmtTime(x), l.gap)
		}
	})

	t.Run("lateAgain twice for the same recovery keeps the mark", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		a := f.lastSnapshot(pre)
		x := a.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		tr := f.m.byID[pre]
		l := laneOf(f, 1, pre)
		y := f.now().Add(-time.Minute)
		f.m.gapSeq++
		l.gap = &gap{from: y, seq: f.m.gapSeq}
		l.lateSet, l.lateFrom, l.genuine, l.hasAge = true, y, true, false
		f.m.lateAgain(tr, l, f.m.mono())
		if l.gap == nil || l.gap.lateOver != tr.active {
			t.Fatalf("setup: the late start's gap is %+v, want the mark", l.gap)
		}
		l.lateSet, l.lateFrom, l.genuine = true, y, true
		f.m.lateAgain(tr, l, f.m.mono())
		if l.gap == nil || l.gap.lateOver != tr.active {
			t.Fatalf("the second late start lost the mark: %+v", l.gap)
		}
		f.complete(a, 1)
		if l.gap == nil || l.gap.lateOver != nil {
			t.Fatalf("the completion left the mark: %+v", l.gap)
		}
		if containsTime(l.gap.asked, x) {
			t.Fatalf("the completion left the start %s in the gap's asked: %v", fmtTime(x), l.gap.asked)
		}
	})

	t.Run("addAsked by another reason clears the late start's mark", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.bothUp(1, 2)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		p := f.lastSnapshot(pre)
		x := p.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		l := f.m.session(sid(2)).lane(pre)
		f.advance(time.Second)
		f.live(2, pre, 0)
		y := l.checkpoint
		if !y.After(x) {
			t.Fatalf("setup: the checkpoint %s is not past the recovery's start %s", fmtTime(y), fmtTime(x))
		}
		f.advance(time.Second)
		f.live(2, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		f.live(2, pre, 0)
		f.advance(10 * time.Millisecond)
		if l.gap == nil || l.gap.lateOver != f.m.byID[pre].active || !containsTime(l.gap.asked, x) {
			t.Fatalf("setup: the late start's gap is %+v, want the mark and the start %s", l.gap, fmtTime(x))
		}
		f.snapshotComplete(2, pre, p.requestID)
		f.lost(2)
		f.reopened(2)
		if l.gap == nil || l.gap.lateOver != nil {
			t.Fatalf("the loss did not clear the mark: %+v", l.gap)
		}
		f.complete(p, 1)
		if l.gap == nil || !containsTime(l.gap.asked, x) {
			t.Fatalf("the completion dropped the start %s of the loss: %+v", fmtTime(x), l.gap)
		}
	})

	t.Run("timed completion settles the late start's mark into the gap's repeat", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.bothUp(1, 2)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		p := f.lastSnapshot(pre)
		x := p.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		l := f.m.session(sid(2)).lane(pre)
		f.advance(time.Second)
		f.live(2, pre, 0)
		y := l.checkpoint
		if !y.After(x) {
			t.Fatalf("setup: the checkpoint %s is not past the recovery's start %s", fmtTime(y), fmtTime(x))
		}
		f.advance(time.Second)
		f.live(2, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		f.live(2, pre, 0)
		f.advance(10 * time.Millisecond)
		if l.gap == nil || l.gap.lateOver != f.m.byID[pre].active || !containsTime(l.gap.asked, x) {
			t.Fatalf("setup: the late start's gap is %+v, want the mark and the start %s", l.gap, fmtTime(x))
		}
		f.complete(p, 1, 2)
		if l.gap == nil || l.gap.lateOver != nil {
			t.Fatalf("the completion left the mark: %+v", l.gap)
		}
		if containsTime(l.gap.asked, x) {
			t.Fatalf("the completion left the start %s in the gap's asked: %v", fmtTime(x), l.gap.asked)
		}
		if !l.gap.repeat.set || !l.gap.repeat.at.Equal(x) {
			t.Fatalf("the gap's repeat is %+v, want %s", l.gap.repeat, fmtTime(x))
		}
		next := f.lastSnapshot(pre)
		if next.requestID == p.requestID {
			t.Fatalf("no new request after the completion: still %d", next.requestID)
		}
		if !next.after.Equal(x) {
			t.Fatalf("the request after starts %s, want the repeated start %s", fmtTime(next.after), fmtTime(x))
		}
	})

	t.Run("completion settles a dropped timed start into the repeat", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		first := f.lastSnapshot(pre)
		if !first.after.IsZero() {
			t.Fatal("setup: the first request is not a full snapshot")
		}
		l := laneOf(f, 1, pre)
		s := f.now().Add(-time.Second)
		l.lateSet, l.lateFrom = true, f.now().Add(-time.Minute)
		l.lateAsked = starts(nil).with(s)
		f.complete(first, 1)
		if containsTime(l.lateAsked, s) {
			t.Fatalf("the completion did not settle the timed start %s: %v", fmtTime(s), l.lateAsked)
		}
		if !l.repeat.set || !l.repeat.at.Equal(s) {
			t.Fatalf("the dropped timed start %s did not join the repeat: %+v", fmtTime(s), l.repeat)
		}
	})

	t.Run("lateFound keeps a judged zero of an unfinished full snapshot", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		p := f.lastSnapshot(pre)
		if !p.after.IsZero() {
			t.Fatal("setup: the first request is not a full snapshot")
		}
		f.live(1, pre, 0)
		f.advance(time.Second)
		f.snapshotCompleteReceived(1, pre, p.requestID)
		f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
		l := laneOf(f, 1, pre)
		if len(l.jumps) != 1 || !l.jumps[0].unfinished.fullSnapshot() {
			t.Fatalf("setup: the unfinished recovery's jump is %+v, want the judged zero", l.jumps)
		}
		// the lane is judged without a tick, which could ask for a full snapshot again first: one
		// in flight would be a source of the zero of its own
		f.clock.advance(2 * time.Minute)
		f.m.lateFound(f.m.byID[pre], f.m.session(sid(1)), l, l.checkpointAt(l.lastAt), f.m.mono(), true)
		if f.m.byID[pre].active != nil {
			t.Fatal("setup: another recovery is in flight")
		}
		if !l.lateSet || !l.lateAsked.fullSnapshot() {
			t.Fatalf("the late start is %v, starts %v, want the judged zero kept", l.lateSet, l.lateAsked)
		}
	})

	t.Run("lateFound ignores a repeat before the late start", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		req := f.lastSnapshot(pre)
		x := req.after
		if x.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		f.advance(time.Second)
		f.live(1, pre, 0)
		l := laneOf(f, 1, pre)
		y := l.checkpoint
		if !y.After(x) {
			t.Fatalf("setup: the checkpoint %s is not past the recovery's start %s", fmtTime(y), fmtTime(x))
		}
		f.complete(req, 1)
		if len(l.jumps) != 1 || !l.jumps[0].repeat.set || !l.jumps[0].repeat.at.Equal(x) {
			t.Fatalf("setup: the completion's jump does not repeat %s: %+v", fmtTime(x), l.jumps)
		}
		for range 12 {
			f.advance(10 * time.Second)
			f.alive(pre)
			f.alive(live)
			f.m.tick()
		}
		if !l.lateSet {
			t.Fatal("setup: the quiet lane is not late")
		}
		if l.repeat.set {
			t.Fatalf("the late start took a repeat %s before the late start %s", fmtTime(l.repeat.at), fmtTime(l.lateFrom))
		}
		n := len(f.snapshots(pre))
		if !f.bothTake(600, -1, func() bool { return len(f.snapshots(pre)) > n }) {
			t.Fatal("no request once the lane is on time again")
		}
		next := f.lastSnapshot(pre)
		if next.after.Before(y) {
			t.Fatalf("the request starts %s, before the late start %s", fmtTime(next.after), fmtTime(y))
		}
	})

	t.Run("lateFound takes a gap back with its repeat", func(t *testing.T) {
		f := upWith(t, all)
		s := f.m.session(sid(1))
		l := s.lane(pre)
		from := f.now().Add(-time.Minute)
		rep := f.now().Add(-30 * time.Second)
		l.gap = &gap{from: from, onlyLate: true, repeat: repeatStart{at: rep, set: true}}
		f.m.lateFound(f.m.byID[pre], s, l, f.now(), f.m.mono(), true)
		if l.gap != nil {
			t.Fatalf("the only-late gap was not taken back: %+v", l.gap)
		}
		if !l.repeat.set || !l.repeat.at.Equal(rep) {
			t.Fatalf("the taken-back gap's repeat was lost: %+v", l.repeat)
		}
	})

	t.Run("cancelled reset gives the repeat back", func(t *testing.T) {
		f := upWith(t, all)
		s := f.m.session(sid(1))
		l := s.lane(pre)
		from := f.now().Add(-time.Minute)
		rep := f.now().Add(-30 * time.Second)
		l.gap = &gap{from: from, pendingReset: true, fromLate: true, lateFrom: from, repeat: repeatStart{at: rep, set: true}}
		f.m.dropPending(s)
		if l.gap != nil {
			t.Fatalf("the pending reset's gap was not dropped: %+v", l.gap)
		}
		if !l.repeat.set || !l.repeat.at.Equal(rep) {
			t.Fatalf("the cancelled reset did not give the repeat back: %+v", l.repeat)
		}
	})

	t.Run("judge keeps judged and repeat apart", func(t *testing.T) {
		f, clamped, l := clampedAfterALoss(t)
		f.live(1, live, 25*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		if !l.repeat.set || !l.repeat.at.Equal(clamped.after) {
			t.Fatalf("the repeat is %+v, want %s", l.repeat, fmtTime(clamped.after))
		}
		if containsTime(l.lateAsked, clamped.after) {
			t.Fatalf("the completed recovery's start %s was kept in lateAsked: %v", fmtTime(clamped.after), l.lateAsked)
		}
	})

	t.Run("close unknown age keeps judged and repeat apart", func(t *testing.T) {
		f, clamped, l := clampedAfterALoss(t)
		f.clock.advance(time.Hour)
		f.m.beginClosing()
		f.m.sampleAtClose(factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp()})
		if !l.lateSet {
			t.Fatal("setup: the lane is not late")
		}
		if !l.repeat.set || !l.repeat.at.Equal(clamped.after) {
			t.Fatalf("the repeat is %+v, want %s", l.repeat, fmtTime(clamped.after))
		}
		if containsTime(l.lateAsked, clamped.after) {
			t.Fatalf("the completed recovery's start %s was kept in lateAsked: %v", fmtTime(clamped.after), l.lateAsked)
		}
	})

	t.Run("jumpedBy ignores starts at or before the jump's checkpoint", func(t *testing.T) {
		var l lane
		base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		from := base.Add(10 * time.Minute)
		at := base.Add(5 * time.Minute)
		l.jumps = []jump{{
			at:         time.Second,
			from:       from,
			before:     from,
			asked:      starts(nil).with(at),
			unfinished: starts(nil).with(at),
			repeat:     repeatStart{at: at, set: true},
			clamped:    true,
		}}
		j := l.jumpedBy(2 * time.Second)
		if j.set || len(j.asked) != 0 || len(j.unfinished) != 0 || j.repeat.set {
			t.Fatalf("jumpedBy kept starts at or before the jump's checkpoint: %+v", j)
		}
	})

	t.Run("joined jumps keep the earlier repeat", func(t *testing.T) {
		var l lane
		base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		oldest := base.Add(time.Minute)
		second := base.Add(4 * time.Minute)
		rest := base.Add(3 * time.Minute)
		l.jump(time.Second, nil, nil, repeatStart{at: oldest, set: true}, base, base, false)
		l.jump(2*time.Second, nil, nil, repeatStart{at: second, set: true}, base, base.Add(30*time.Second), false)
		for i := range maxJumps {
			l.jump(time.Duration(i+3)*time.Second, nil, nil, repeatStart{at: rest, set: true}, base, base.Add(time.Minute), false)
		}
		if len(l.jumps) != maxJumps {
			t.Fatalf("%d jumps, want %d", len(l.jumps), maxJumps)
		}
		if !l.jumps[0].repeat.set || !l.jumps[0].repeat.at.Equal(oldest) {
			t.Fatalf("the joined jump's repeat is %+v, want %s", l.jumps[0].repeat, fmtTime(oldest))
		}
		if !l.jumps[0].before.Equal(base) {
			t.Fatalf("the joined jump's before is %s, want %s", fmtTime(l.jumps[0].before), fmtTime(base))
		}
	})

	t.Run("gap.start", func(t *testing.T) {
		from := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		rep := from.Add(-time.Minute)
		g := &gap{from: from, repeat: repeatStart{at: rep, set: true}}
		expectTime(t, g.start(), rep, "the gap's start")
	})

	t.Run("oldestAskedGap", func(t *testing.T) {
		f := upWith(t, all)
		l := laneOf(f, 1, pre)
		from := f.now()
		rep := from.Add(-time.Minute)
		l.gap = &gap{from: from, repeat: repeatStart{at: rep, set: true}}
		expectTime(t, f.m.oldestAskedGap(f.m.byID[pre], from), rep, "the oldest asked start")
	})

	t.Run("earliestInWindow", func(t *testing.T) {
		f := upWith(t, all)
		l := laneOf(f, 1, pre)
		rep := f.now().Add(-time.Minute)
		l.gap = &gap{repeat: repeatStart{at: rep, set: true}}
		tr := f.m.byID[pre]
		got, ok := f.m.earliestInWindow(tr, rep.Add(-time.Second))
		expect(t, ok, true, "a start inside the window")
		expectTime(t, got, rep, "the earliest start in the window")
		_, ok = f.m.earliestInWindow(tr, rep.Add(time.Second))
		expect(t, ok, false, "no start inside the window")
	})

	t.Run("resumePoint", func(t *testing.T) {
		f := upWith(t, all)
		l := laneOf(f, 1, pre)
		rep := f.now().Add(-time.Minute)
		l.lateSet, l.lateFrom = true, f.now()
		l.repeat = repeatStart{at: rep, set: true}
		got, ok := f.m.resumePoint(f.m.byID[pre])
		expect(t, ok, true, "a resume point")
		expectTime(t, got, rep, "the resume point lowered by the repeat")
	})

	t.Run("held late alive judged and repeat", func(t *testing.T) {
		f := upWith(t, all)
		l := laneOf(f, 1, pre)
		from := f.now()
		rep := f.now().Add(-2 * time.Minute)
		judged := f.now().Add(-3 * time.Minute)
		l.held = []heldLate{{at: 1, jumped: priorJumps{repeat: repeatStart{at: rep, set: true}}}}
		l.jumps = []jump{{at: 2, from: from, before: from, unfinished: starts(nil).with(time.Time{}).with(judged)}}
		tr := f.m.byID[pre]
		got, ok := f.m.resumePoint(tr)
		expect(t, ok, true, "a resume point")
		expectTime(t, got, judged, "the resume point lowered by the held alive's judged start")
		expect(t, f.m.owesFullSnapshot(tr), true, "the judged zero of the completion after the held alive owes a full snapshot")

		f2 := upWith(t, all)
		l2 := laneOf(f2, 1, pre)
		from2 := f2.now()
		rep2 := f2.now().Add(-2 * time.Minute)
		jumpRep := f2.now().Add(-3 * time.Minute)
		l2.held = []heldLate{{at: 1, jumped: priorJumps{repeat: repeatStart{at: rep2, set: true}}}}
		l2.jumps = []jump{{at: 2, from: from2, before: from2, unfinished: starts(nil).with(time.Time{}), repeat: repeatStart{at: jumpRep, set: true}}}
		tr2 := f2.m.byID[pre]
		got2, ok2 := f2.m.resumePoint(tr2)
		expect(t, ok2, true, "a resume point")
		expectTime(t, got2, jumpRep, "the resume point lowered by the jump's repeat")

		f3 := upWith(t, all)
		l3 := laneOf(f3, 1, pre)
		from3 := f3.now()
		heldJudged := f3.now().Add(-3 * time.Minute)
		rep3 := f3.now().Add(-2 * time.Minute)
		l3.held = []heldLate{{at: 1, jumped: priorJumps{unfinished: starts(nil).with(time.Time{}).with(heldJudged), repeat: repeatStart{at: rep3, set: true}}}}
		l3.jumps = []jump{{at: 2, from: from3, before: from3, unfinished: starts(nil).with(time.Time{})}}
		tr3 := f3.m.byID[pre]
		got3, ok3 := f3.m.resumePoint(tr3)
		expect(t, ok3, true, "a resume point")
		expectTime(t, got3, heldJudged, "the resume point lowered by the held alive's prior judged start")
		expect(t, f3.m.owesFullSnapshot(tr3), true, "the judged zero of the completion after the held alive owes a full snapshot")

		f4 := upWith(t, all)
		l4 := laneOf(f4, 1, pre)
		from4 := f4.now()
		heldRep := f4.now().Add(-3 * time.Minute)
		l4.held = []heldLate{{at: 1, jumped: priorJumps{repeat: repeatStart{at: heldRep, set: true}}}}
		l4.jumps = []jump{{at: 2, from: from4, before: from4, unfinished: starts(nil).with(time.Time{})}}
		tr4 := f4.m.byID[pre]
		got4, ok4 := f4.m.resumePoint(tr4)
		expect(t, ok4, true, "a resume point")
		expectTime(t, got4, heldRep, "the resume point lowered by the held alive's prior repeat")
	})

	t.Run("noteWouldReset", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(10 * time.Second)
		s := f.m.session(sid(1))
		l := s.lane(pre)
		rep := f.now().Add(-time.Minute)
		l.lateSet, l.lateFrom = true, f.now()
		l.repeat = repeatStart{at: rep, set: true}
		f.m.noteWouldReset(s)
		expect(t, l.resetNoted, true, "the reset decision recorded")
		expectTime(t, l.resetFrom, rep, "where the reset would open the gap")
	})

	t.Run("holdLanesAt and clockLanes lower repeats", func(t *testing.T) {
		f := upWith(t, all)
		tr := f.m.byID[pre]
		l := laneOf(f, 1, pre)
		later := f.now().Add(30 * time.Minute)
		l.gap = &gap{from: later, repeat: repeatStart{at: later, set: true}}
		l.lateSet, l.lateFrom = true, later
		l.repeat = repeatStart{at: later, set: true}
		point := f.now().Add(-time.Minute)
		f.m.holdLanesAt(tr, point)
		if !l.gap.repeat.set || !l.gap.repeat.at.Equal(point) || !l.repeat.set || !l.repeat.at.Equal(point) {
			t.Fatalf("holdLanesAt did not lower the repeats: gap %+v lane %+v", l.gap.repeat, l.repeat)
		}
		now := f.now()
		l.unclocked, l.unclockedAt, l.unclockedTo = true, f.stamp(), now.Add(time.Hour)
		l.gap = &gap{from: later, repeat: repeatStart{at: later, set: true}}
		l.lateSet, l.lateFrom = true, later
		l.repeat = repeatStart{at: later, set: true}
		f.m.clockLanes(tr)
		got := tr.pointNow(l.unclockedAt)
		if !l.gap.repeat.set || !l.gap.repeat.at.Equal(got) || !l.repeat.set || !l.repeat.at.Equal(got) {
			t.Fatalf("clockLanes did not lower the repeats to %s: gap %+v lane %+v", fmtTime(got), l.gap.repeat, l.repeat)
		}
	})
}

// TestLateCompleted_LaneWithoutMarkerAndDroppedRecoveryKeepTheStart: a lane that did not see the
// marker and a session that dropped the recovery keep the recovery's start to ask it again.
func TestLateCompleted_LaneWithoutMarkerAndDroppedRecoveryKeepTheStart(t *testing.T) {
	t.Run("lane opened after the request did not see the marker", func(t *testing.T) {
		f := upWith(t, all)
		f.runWithAlives(30 * time.Second)
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		req := f.lastSnapshot(pre)
		if req.after.IsZero() {
			t.Fatal("setup: the recovery of the loss is a full snapshot")
		}
		f.open(2, all)
		l := f.m.session(sid(2)).lane(pre)
		f.advance(time.Second)
		f.live(2, pre, 40*time.Second)
		if !l.lateSet {
			t.Fatal("setup: the lane of session 2 is not late")
		}
		f.complete(req, 1)
		if !containsTime(l.lateAsked, req.after) {
			t.Fatalf("the lane that did not see the marker did not keep the start %s: %v", fmtTime(req.after), l.lateAsked)
		}
		if l.repeat.set {
			t.Fatalf("the lane that did not see the marker got a repeat: %+v", l.repeat)
		}
	})

	t.Run("lane taken out of the recovery keeps the start in its late start", func(t *testing.T) {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.open(2, all)
		f.startFeed()
		f.bothUp(1, 2)
		f.advance(10 * time.Second)
		f.live(2, pre, 40*time.Second)
		l2 := f.m.session(sid(2)).lane(pre)
		if !l2.lateSet {
			t.Fatal("setup: session 2 is not late")
		}
		f.lost(1)
		f.reopened(1)
		f.alive(pre)
		req := f.lastSnapshot(pre)
		f.m.recoveryDiscarded(sid(2), pre, req.requestID)
		f.complete(req, 1)
		if !containsTime(l2.lateAsked, req.after) {
			t.Fatalf("the lane taken out of the recovery did not keep the start %s: %v", fmtTime(req.after), l2.lateAsked)
		}
		if l2.repeat.set {
			t.Fatalf("the lane taken out of the recovery got a repeat: %+v", l2.repeat)
		}
	})

	t.Run("session that dropped the recovery keeps the start in its gap", func(t *testing.T) {
		f, x, req := lanePastARecoveryStart(t)
		l := laneOf(f, 1, pre)
		f.m.recoveryDiscarded(sid(1), pre, req.requestID)
		if l.gap == nil || !containsTime(l.gap.asked, x) {
			t.Fatalf("the dropped recovery's gap does not keep the start %s: %+v", fmtTime(x), l.gap)
		}
		if l.repeat.set {
			t.Fatalf("the dropped recovery set a repeat: %+v", l.repeat)
		}
		f.complete(req, 2)
		if l.gap == nil || !containsTime(l.gap.asked, x) {
			t.Fatalf("the completion of the recovery dropped the start %s: %+v", fmtTime(x), l.gap)
		}
	})
}

// TestLateCompleted_RepeatedGapStartBeforeItsOwnStart: a timed recovery from x covers a
// producer gap that began before the lane's checkpoint c; it completes, the lane takes
// nothing after it, its queue is lost and the next recovery asks from x. Completing that one
// while the lane is late repeats no later than x, and the recovery after it moves on.
func TestLateCompleted_RepeatedGapStartBeforeItsOwnStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.advance(time.Second)
	f.live(1, pre, 0)
	l := laneOf(f, 1, pre)
	c := l.checkpoint
	f.advance(time.Second)
	f.unsubscribed(pre)
	tr := f.m.byID[pre]
	if tr.gap == nil || !tr.gap.from.Before(c) {
		t.Fatalf("setup: the producer's gap is %+v, want a start before the checkpoint %s", tr.gap, fmtTime(c))
	}
	x := tr.gap.from
	first := f.lastSnapshot(pre)
	if first.after.IsZero() || !first.after.Equal(x) {
		t.Fatalf("setup: the recovery is %s, want the producer gap's start %s", fmtTime(first.after), fmtTime(x))
	}
	f.complete(first, 1)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	second := f.lastSnapshot(pre)
	if second.requestID == first.requestID || !second.after.Equal(x) {
		t.Fatalf("the recovery after the loss is %d, a start %s, want %s", second.requestID, fmtTime(second.after), fmtTime(x))
	}
	f.advance(time.Second)
	f.live(1, pre, 40*time.Second)
	if !l.lateSet {
		t.Fatal("setup: the lane is not late")
	}
	f.complete(second, 1)
	if !l.repeat.set || l.repeat.at.After(x) {
		t.Fatalf("the repeat is %+v, want no later than %s", l.repeat, fmtTime(x))
	}
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	third := f.lastSnapshot(pre)
	if third.requestID == second.requestID {
		t.Fatal("no request after the completion")
	}
	if third.after.IsZero() || third.after.After(x) {
		t.Fatalf("the recovery after the completion starts %s, want no later than %s", fmtTime(third.after), fmtTime(x))
	}
	f.complete(third, 1)
	f.runWithAlives(61 * time.Second)
	f.live(1, pre, 40*time.Second)
	if !l.lateSet {
		t.Fatal("setup: the lane is not late again")
	}
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	fourth := f.lastSnapshot(pre)
	if fourth.requestID == third.requestID {
		t.Fatal("no request after the next completion")
	}
	if !fourth.after.After(x) {
		t.Fatalf("the next request starts %s, want after %s", fmtTime(fourth.after), fmtTime(x))
	}
}

// TestLateCompleted_CompletedFullSnapshotNotReadFromGivenUpJumps: a full snapshot that
// session 1 saw the marker of is given up when session 2 loses its queue; the retry
// completes before session 1 takes anything. When session 1 then turns quiet and is on time
// again, no full snapshot is asked for again and the resume point is not zero.
func TestLateCompleted_CompletedFullSnapshotNotReadFromGivenUpJumps(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, types.PrematchOnlyMessageInterest)
	f.open(2, types.PrematchOnlyMessageInterest)
	f.startFeed()
	f.alive(pre)
	first := f.lastSnapshot(pre)
	if !first.after.IsZero() {
		t.Fatalf("setup: the first request is a start %s, want a full snapshot", fmtTime(first.after))
	}
	f.live(1, pre, 0)
	f.snapshotCompleteReceived(1, pre, first.requestID)
	l := laneOf(f, 1, pre)
	f.lost(2)
	f.reopened(2)
	f.alive(pre)
	retry := f.lastSnapshot(pre)
	if retry.requestID == first.requestID || !retry.after.IsZero() {
		t.Fatalf("setup: the retry is %d, a start %s, want a full snapshot", retry.requestID, fmtTime(retry.after))
	}
	if len(l.jumps) == 0 || !l.jumps[0].unfinished.fullSnapshot() {
		t.Fatalf("setup: the given-up snapshot's jump is %+v, want the judged zero", l.jumps)
	}
	f.complete(retry, 1, 2)
	if l.jumps[0].unfinished.fullSnapshot() {
		t.Fatalf("the completed snapshot did not settle the judged zero: %+v", l.jumps)
	}
	for range 30 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
		}
		f.m.tick()
	}
	if !l.lateSet {
		t.Fatal("setup: the quiet lane is not late")
	}
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	expect(t, countFullSnapshots(f, pre), 2, "full snapshots asked for")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.IsZero(), false, "the resume point is timed")
}

// TestLateCompleted_LossOfNewQueueKeepsRepeatOfOldQueue: a lane late with a repeat x earlier
// than its late start has a delivery of the new queue generation handled before the end of
// the old one; the gap of the loss asks from no later than x.
func TestLateCompleted_LossOfNewQueueKeepsRepeatOfOldQueue(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	first := f.lastSnapshot(pre)
	x := first.after
	if x.IsZero() {
		t.Fatal("setup: the recovery of the loss is a full snapshot")
	}
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 40*time.Second)
	l := laneOf(f, 1, pre)
	if !l.lateSet {
		t.Fatal("setup: the lane is not late")
	}
	f.complete(first, 1)
	if !l.repeat.set || !l.repeat.at.Equal(x) {
		t.Fatalf("setup: the completion did not hand on %s: %+v", fmtTime(x), l.repeat)
	}
	next := f.gen(1) + 1
	f.advance(10 * time.Millisecond)
	behind := f.now().Add(-40 * time.Second)
	f.m.processed(sid(1), next, pre, behind, behind, f.stamp(), 0)
	if l.evGen != next {
		t.Fatalf("setup: the delivery of the new queue is no evidence: evGen %d, want %d", l.evGen, next)
	}
	f.lost(1)
	if l.gap == nil || !l.gap.repeat.set || !l.gap.repeat.at.Equal(x) {
		t.Fatalf("the loss gap's repeat is %+v, want %s", l.gap, fmtTime(x))
	}
	if !l.lateSet || !l.repeat.set {
		t.Fatalf("setup: the lane lost its own late state: late %v, repeat %+v", l.lateSet, l.repeat)
	}
	f.reopened(1)
	f.alive(pre)
	req := f.lastSnapshot(pre)
	if req.requestID == first.requestID {
		t.Fatal("no request after the loss")
	}
	if req.after.After(x) {
		t.Fatalf("the recovery of the loss starts %s, later than the repeat %s", fmtTime(req.after), fmtTime(x))
	}
	// the lane is late all the while: the recovery that repeated x settles the lane's own copy of it
	if !l.lateSet {
		t.Fatal("setup: the lane is not late")
	}
	f.complete(req, 1)
	if l.repeat.set && !l.repeat.at.After(x) {
		t.Fatalf("the lane still has %s to repeat after the recovery that repeated %s", fmtTime(l.repeat.at), fmtTime(x))
	}
	f.runWithAlives(61 * time.Second)
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	after := f.lastSnapshot(pre)
	if after.requestID == req.requestID || !after.after.After(x) {
		t.Fatalf("the request after it is %d, a start %s, want a new one after %s", after.requestID, fmtTime(after.after), fmtTime(x))
	}
}

// TestLateCompleted_LaneKeepsItsRepeatThroughARecoveryNotItsOwn: a lane that stays late keeps the
// start to repeat of a completed recovery, on itself and on the completion's jump. The next
// recovery that completes is the producer's, not one the lane's own gap asked for: the lane
// keeps the start, as what the recovery sent went into its backlog, or the part of it still
// inside the window, from where the recovery asked.
func TestLateCompleted_LaneKeepsItsRepeatThroughARecoveryNotItsOwn(t *testing.T) {
	const fullSnapshotInstead = time.Duration(-1)
	for _, tc := range []struct {
		name     string
		offset   time.Duration
		edge     time.Duration // the start of the window it judged, from x; 0 for a recovery not clamped to it
		complete bool
		want     time.Duration // the start to repeat the lane has left, from x
	}{
		{"asked from before it, for another gap", -10 * time.Second, 0, true, 0},
		{"asked from it, for another gap", 0, 0, true, 0},
		{"asked from after it", 10 * time.Second, 0, true, 0},
		{"asked from the edge of a window it was before", 10 * time.Second, 5 * time.Second, true, 10 * time.Second},
		{"asked from the edge of a window it was in", 10 * time.Second, -5 * time.Second, true, 0},
		{"a full snapshot", fullSnapshotInstead, 0, true, 0},
		{"given up", 0, 0, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			l := laneOf(f, 1, pre)
			f.live(1, pre, 40*time.Second)
			if !l.lateSet {
				t.Fatal("setup: the lane is not late")
			}
			f.complete(req, 1, 2)
			if !l.repeat.set || !l.repeat.at.Equal(x) || len(l.jumps) != 1 || !l.jumps[0].repeat.at.Equal(x) {
				t.Fatalf("setup: the completion did not hand on %s: %+v, jumps %+v", fmtTime(x), l.repeat, l.jumps)
			}
			f.unsubscribed(pre)
			f.advance(10 * time.Millisecond)
			next := f.lastSnapshot(pre)
			a := f.m.byID[pre].active
			if next.requestID == req.requestID || a == nil {
				t.Fatal("setup: the producer's own gap is not asked for")
			}
			a.after = x.Add(tc.offset)
			if tc.offset == fullSnapshotInstead {
				a.after = time.Time{}
			}
			if tc.edge != 0 {
				a.beforeWindow, a.netAfter = true, x.Add(tc.edge)
			}
			if tc.complete {
				f.complete(next, 1, 2)
			} else {
				f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
			}
			expect(t, l.repeat.set && l.jumps[0].repeat.set, true, "the lane and the jump still have a start to repeat")
			expectTime(t, l.repeat.at, x.Add(tc.want), "the lane's start to repeat")
			expectTime(t, l.jumps[0].repeat.at, x.Add(tc.want), "the jump's start to repeat")
		})
	}
}

// TestLateCompleted_RepeatOfALaneOnTimeDuringTheRepeatIsKept: two late lanes hold the same
// start to repeat, the queue of one is lost, and its recovery repeats the start. The other lane
// is on time again while that recovery is in flight, so its copy is in a gap of its own when the
// recovery completes. It keeps the start there: the replay came while the lane was late.
func TestLateCompleted_RepeatOfALaneOnTimeDuringTheRepeatIsKept(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration // of where the recovery asks from, from the start to repeat
		lost   bool
		kept   bool
	}{
		{"asked from it", 0, false, true},
		{"asked from after it", time.Millisecond, false, true},
		{"its queue lost too", 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			f.live(2, pre, 0)
			f.advance(10 * time.Millisecond)
			f.live(1, pre, 40*time.Second)
			f.live(2, pre, 40*time.Second)
			f.complete(req, 1, 2)
			l := laneOf(f, 2, pre)
			if !l.repeat.set || !l.repeat.at.Equal(x) || !laneOf(f, 1, pre).repeat.set {
				t.Fatalf("setup: the completion did not hand on %s: %+v", fmtTime(x), l.repeat)
			}
			// a delivery taken after the completion, still late: the loss does not reach back over it
			f.advance(10 * time.Millisecond)
			f.live(1, pre, 40*time.Second)
			f.lost(1)
			f.reopened(1)
			f.alive(pre)
			f.advance(10 * time.Millisecond)
			repeat := f.lastSnapshot(pre)
			if repeat.requestID == req.requestID || !repeat.after.Equal(x) {
				t.Fatalf("setup: the request is %d, a start %s, want one from %s", repeat.requestID, fmtTime(repeat.after), fmtTime(x))
			}
			f.m.byID[pre].active.after = x.Add(tc.offset)
			f.advance(time.Second)
			f.live(2, pre, 0)
			f.m.tick()
			if l.gap == nil || !l.gap.repeat.set || !l.gap.repeat.at.Equal(x) || f.lastSnapshot(pre).requestID != repeat.requestID {
				t.Fatalf("setup: the lane's gap is %+v, want one that repeats %s", l.gap, fmtTime(x))
			}
			if tc.lost {
				// the lane has the snapshot_complete already, so the recovery goes on for the other
				f.complete(repeat, 2)
				f.lost(2)
				f.reopened(2)
				if a := f.m.byID[pre].active; a == nil || a.requestID != repeat.requestID {
					t.Fatal("setup: the loss ended the recovery")
				}
				f.complete(repeat, 1)
			} else {
				f.complete(repeat, 1, 2)
			}
			if a := f.m.byID[pre].active; a != nil && a.requestID == repeat.requestID {
				t.Fatal("setup: the recovery did not complete")
			}
			if l.gap == nil {
				t.Fatal("the completion closed a gap it does not cover")
			}
			expect(t, l.gap.repeat.set && l.gap.repeat.at.Equal(x), tc.kept, "the gap still has the start to repeat")
		})
	}
}

// TestLateCompleted_RepeatOfAProducerWithNoRecoveryWindow: a start to repeat, and one of a
// recovery that did not reach the session, are asked from for a producer with no stateful
// recovery window too, where the published resume point is.
func TestLateCompleted_RepeatOfAProducerWithNoRecoveryWindow(t *testing.T) {
	for _, undelivered := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed late", true: "undelivered"}[undelivered], func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 0)
			x := f.now().Add(-time.Hour)
			f.cat.from[pre] = x
			f.open(1, types.PrematchOnlyMessageInterest)
			f.startFeed()
			f.alive(pre)
			req := f.lastSnapshot(pre)
			expectTime(t, req.after, x, "setup: the first recovery's start")
			// the session finishes a message: its own late start lies after x
			f.live(1, pre, 0)
			f.advance(10 * time.Millisecond)
			f.live(1, pre, 40*time.Second)
			f.complete(req, 1)
			l := laneOf(f, 1, pre)
			if !l.lateSet || !l.lateFrom.After(x) || !l.repeat.set || !l.repeat.at.Equal(x) {
				t.Fatalf("setup: late %v from %s, the completion did not hand on %s: %+v", l.lateSet, fmtTime(l.lateFrom), fmtTime(x), l.repeat)
			}
			if undelivered {
				l.repeat, l.lateAsked = repeatStart{}, starts(nil).with(x)
			}
			for range 300 {
				if f.lastSnapshot(pre).requestID != req.requestID {
					break
				}
				f.advance(time.Second)
				f.alive(pre)
				f.live(1, pre, 0)
			}
			next := f.lastSnapshot(pre)
			if next.requestID == req.requestID {
				t.Fatal("no request once the lane is on time again")
			}
			expectTime(t, next.after, x, "the next recovery's start")
			at, ok := f.m.resumePoint(f.m.byID[pre])
			expect(t, ok, true, "a resume point")
			expectTime(t, at, x, "the resume point while the repeat is in flight")
			f.complete(next, 1)
			if at, ok = f.m.resumePoint(f.m.byID[pre]); !ok || !at.After(x) {
				t.Fatalf("the resume point after the repeat is %s (%v), want one after %s", fmtTime(at), ok, fmtTime(x))
			}
		})
	}
}

// TestLateCompleted_FullSnapshotClosesAGapWithTheStartItRepeats: the lane is on time again, its
// start to repeat is in the gap that asks for it, and the request is a full snapshot, as the lane
// missed one. It closes the gap as it closes any other, and nothing is asked from the start again.
func TestLateCompleted_FullSnapshotClosesAGapWithTheStartItRepeats(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	l := laneOf(f, 1, pre)
	f.live(1, pre, 40*time.Second)
	f.complete(req, 1, 2)
	if !l.repeat.set || !l.repeat.at.Equal(x) {
		t.Fatalf("setup: the completion did not hand on %s: %+v", fmtTime(x), l.repeat)
	}
	l.missedFull = true
	if !f.bothTake(300, -1, func() bool { return f.lastSnapshot(pre).requestID != req.requestID }) {
		t.Fatal("setup: no request once the lane is on time again")
	}
	full := f.lastSnapshot(pre)
	if !full.after.IsZero() || l.gap == nil || !l.gap.repeat.set || !l.gap.repeat.at.Equal(x) {
		t.Fatalf("setup: the request starts %s for the gap %+v, want a full snapshot and a gap that repeats %s",
			fmtTime(full.after), l.gap, fmtTime(x))
	}
	f.complete(full, 1, 2)
	if l.gap != nil || l.repeat.set {
		t.Fatalf("the gap is %+v and the lane's start to repeat %+v, want neither", l.gap, l.repeat)
	}
	if f.bothTake(300, -1, func() bool { return f.lastSnapshot(pre).requestID != full.requestID }) {
		t.Fatalf("asked again, from %s", fmtTime(f.lastSnapshot(pre).after))
	}
	if at, ok := f.m.resumePoint(f.m.byID[pre]); !ok || !at.After(x) {
		t.Fatalf("the resume point is %s (%v), want one after %s", fmtTime(at), ok, fmtTime(x))
	}
}

// TestLateCompleted_StartToRepeatWaitsForTheLaneThroughAnotherRecovery: a recovery of the
// producer's own gap goes out while the lane is still late, from its own later start: a repeat
// sent into the backlog could be lost with it. The start to repeat is not settled by it, and is
// asked for once the lane is on time again.
func TestLateCompleted_StartToRepeatWaitsForTheLaneThroughAnotherRecovery(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	l := laneOf(f, 1, pre)
	f.live(1, pre, 40*time.Second)
	f.complete(req, 1, 2)
	if !l.lateSet || !l.repeat.set || !l.repeat.at.Equal(x) {
		t.Fatalf("setup: late %v, the completion did not hand on %s: %+v", l.lateSet, fmtTime(x), l.repeat)
	}
	f.unsubscribed(pre)
	f.advance(10 * time.Millisecond)
	own := f.lastSnapshot(pre)
	if own.requestID == req.requestID || !own.after.After(x) {
		t.Fatalf("setup: the request of the producer's own gap is %d, a start %s", own.requestID, fmtTime(own.after))
	}
	f.complete(own, 1, 2)
	if !l.lateSet || !l.repeat.set || !l.repeat.at.Equal(x) {
		t.Fatalf("late %v, the start to repeat is %+v, want %s", l.lateSet, l.repeat, fmtTime(x))
	}
	if !f.bothTake(300, -1, func() bool { return f.lastSnapshot(pre).requestID != own.requestID }) {
		t.Fatal("no request once the lane is on time again")
	}
	if next := f.lastSnapshot(pre); !next.after.Equal(x) {
		t.Fatalf("the next request starts %s, want %s", fmtTime(next.after), fmtTime(x))
	}
}

// TestLateCompleted_GivenUpColdSnapshotLeavesNoZeroLateStart: a lane that has taken only a
// replayed message sees the marker of a full snapshot that is given up, and the retry completes
// before it takes anything else. When it then turns quiet it is late from the completed
// snapshot's own time, not from nothing, and no third full snapshot is asked for.
func TestLateCompleted_GivenUpColdSnapshotLeavesNoZeroLateStart(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, types.PrematchOnlyMessageInterest)
	f.open(2, types.PrematchOnlyMessageInterest)
	f.startFeed()
	f.alive(pre)
	first := f.lastSnapshot(pre)
	f.processed(1, pre, f.now(), first.requestID)
	f.advance(10 * time.Millisecond)
	f.snapshotCompleteReceived(1, pre, first.requestID)
	l := laneOf(f, 1, pre)
	if !l.checkpoint.IsZero() {
		t.Fatalf("setup: the lane's checkpoint is %s, want none", fmtTime(l.checkpoint))
	}
	f.lost(2)
	f.reopened(2)
	f.alive(pre)
	retry := f.lastSnapshot(pre)
	if retry.requestID == first.requestID || !retry.after.IsZero() || len(l.jumps) != 1 {
		t.Fatalf("setup: the retry is %d, a start %s, jumps %+v", retry.requestID, fmtTime(retry.after), l.jumps)
	}
	asOf := f.m.byID[pre].active.asOf
	f.complete(retry, 1, 2)
	for range 30 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
		}
		f.m.tick()
	}
	if !l.lateSet {
		t.Fatal("setup: the quiet lane is not late")
	}
	expect(t, l.lateFrom.Equal(asOf), true, "late from the completed snapshot's own time")
	point, ok := f.resume(pre)
	expect(t, ok && !point.IsZero(), true, "the resume point is timed")
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	expect(t, countFullSnapshots(f, pre), 2, "full snapshots asked for")
}

// TestLateCompleted_GapOfLatenessAloneHandsOnNothing: the recovery of a gap that only a late
// lane opened completes while the lane is late again. Its start is not asked for once more.
func TestLateCompleted_GapOfLatenessAloneHandsOnNothing(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 40*time.Second)
	f.runWithAlives(time.Second)
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	p := f.lastSnapshot(pre)
	if l.gap == nil || !l.gap.onlyLate || p.after.IsZero() || f.inFlight(pre) == 0 {
		t.Fatalf("setup: the gap is %+v, the request starts %s", l.gap, fmtTime(p.after))
	}
	f.advance(time.Second)
	f.live(1, pre, 40*time.Second)
	if !l.lateSet || !l.lateFrom.After(p.after) {
		t.Fatalf("setup: late %v from %s, want later than %s", l.lateSet, fmtTime(l.lateFrom), fmtTime(p.after))
	}
	late := l.lateFrom
	f.complete(p, 1)
	expect(t, l.repeat.set, false, "a start to repeat")
	f.runWithAlives(61 * time.Second)
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	next := f.lastSnapshot(pre)
	if next.requestID == p.requestID || !next.after.Equal(late) {
		t.Fatalf("the next request is %d, a start %s, want a new one from %s", next.requestID, fmtTime(next.after), fmtTime(late))
	}
}

// TestLateCompleted_LateAgainKeepsAStartTheLossAlreadyAsked: the queue is lost while a timed
// recovery from x is in flight and the recovery survives; the lane is then late and on time
// again. lateAgain does not mark the start the loss gap already asked for, and after the
// completion the next request starts no later than x.
func TestLateCompleted_LateAgainKeepsAStartTheLossAlreadyAsked(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	p := f.lastSnapshot(pre)
	x := p.after
	if x.IsZero() {
		t.Fatal("setup: the recovery of the loss is a full snapshot")
	}
	f.snapshotComplete(2, pre, p.requestID)
	f.advance(time.Second)
	f.live(2, pre, 0)
	l := laneOf(f, 2, pre)
	y := l.checkpoint
	if !y.After(x) {
		t.Fatalf("setup: the checkpoint %s is not past the recovery's start %s", fmtTime(y), fmtTime(x))
	}
	f.lost(2)
	f.reopened(2)
	if l.gap == nil || !containsTime(l.gap.asked, x) {
		t.Fatalf("setup: the loss gap is %+v, want the start %s", l.gap, fmtTime(x))
	}
	f.advance(time.Second)
	f.live(2, pre, 40*time.Second)
	if !l.lateSet {
		t.Fatal("setup: the lane is not late")
	}
	f.live(2, pre, 0)
	f.advance(10 * time.Millisecond)
	if l.gap == nil || l.gap.lateOver != nil {
		t.Fatalf("the late start marked a start the loss gap already asked for: %+v", l.gap)
	}
	if !containsTime(l.gap.asked, x) {
		t.Fatalf("the late start dropped the start %s: %+v", fmtTime(x), l.gap)
	}
	f.complete(p, 1)
	if l.gap == nil || !containsTime(l.gap.asked, x) {
		t.Fatalf("the completion dropped the start %s: %+v", fmtTime(x), l.gap)
	}
	next := f.lastSnapshot(pre)
	if next.requestID == p.requestID {
		t.Fatal("no request after the completion")
	}
	if next.after.After(x) {
		t.Fatalf("the next request starts %s, later than the start %s", fmtTime(next.after), fmtTime(x))
	}
}

// TestLateCompleted_JudgeKeepsJudgedStartOfUnfinishedRecovery: a late delivery is taken while
// a timed recovery from x, before the lane's checkpoint, is in flight; the marker reaches
// that session only and the recovery is given up before the delivery is handled. The late
// start keeps x, and the resume point and the next request are no later than x.
func TestLateCompleted_JudgeKeepsJudgedStartOfUnfinishedRecovery(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.advance(time.Second)
	f.close(2)
	f.snapshotCompleteReceived(1, pre, req.requestID)
	f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
	l := laneOf(f, 1, pre)
	if len(l.jumps) == 0 || !containsTime(l.jumps[len(l.jumps)-1].unfinished, x) {
		t.Fatalf("setup: the unfinished recovery's jump is %+v, want the judged start %s", l.jumps, fmtTime(x))
	}
	f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
	if !l.lateSet {
		t.Fatal("setup: the delivery is late")
	}
	if !containsTime(l.lateAsked, x) {
		t.Fatalf("the late start %v misses the judged start %s", l.lateAsked, fmtTime(x))
	}
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.After(x), false, "the point is no later than the judged start")
	f.alive(pre)
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.advance(10 * time.Millisecond)
	next := f.lastSnapshot(pre)
	expect(t, next.requestID != req.requestID, true, "asked again once the lane is on time")
	expect(t, next.after.After(x), false, "the next request asks from no later than the judged start")
}

// TestLateCompleted_CompletionSettlesTheUnfinishedStartsOfEarlierJumps: the lane keeps the jump of
// a recovery from x that was given up after its marker. The completion of the next recovery
// settles that start when it asked from no later than x, leaves it to repeat when it asked from
// before x, and keeps it as judged when it asked from after x.
func TestLateCompleted_CompletionSettlesTheUnfinishedStartsOfEarlierJumps(t *testing.T) {
	for _, tc := range []struct {
		name           string
		offset         time.Duration
		judged, repeat bool
	}{
		{"asked from before it", -10 * time.Second, false, true},
		{"asked from it", 0, false, false},
		{"asked from after it", 10 * time.Second, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			f.close(2)
			f.snapshotCompleteReceived(1, pre, req.requestID)
			f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
			l := laneOf(f, 1, pre)
			if len(l.jumps) == 0 || !containsTime(l.jumps[len(l.jumps)-1].unfinished, x) {
				t.Fatalf("setup: the unfinished recovery's jump is %+v, want the judged start %s", l.jumps, fmtTime(x))
			}
			kept := len(l.jumps) - 1
			lost := len(l.jumps[kept].asked)
			// jumps joined beyond maxJumps hold more than one start: one earlier than any asked from
			earlier := x.Add(-20 * time.Second)
			l.jumps[kept].unfinished = l.jumps[kept].unfinished.with(earlier)
			f.unsubscribed(pre)
			f.advance(10 * time.Millisecond)
			next := f.lastSnapshot(pre)
			a := f.m.byID[pre].active
			if next.requestID == req.requestID || a == nil {
				t.Fatal("setup: the producer's own gap is not asked for")
			}
			a.after = x.Add(tc.offset)
			f.complete(next, 1)
			if len(l.jumps) <= kept+1 {
				t.Fatalf("setup: the earlier jump is gone: %+v", l.jumps)
			}
			j := l.jumps[kept]
			expect(t, containsTime(j.unfinished, x), tc.judged, "the start is still judged")
			expect(t, containsTime(j.unfinished, earlier), true, "a start before the one asked from stays judged")
			expect(t, j.repeat.set && j.repeat.at.Equal(x), tc.repeat, "the start is left to repeat")
			expect(t, len(j.asked), lost, "starts a lost queue reads")
		})
	}
}

// TestLateCompleted_CompletedSnapshotMovesOnlyAZeroJump: the jump of a given up recovery says
// where the lane was then. A full snapshot that completes afterwards moves it to its own time
// only when the lane had finished nothing, and a timed recovery never does: a later start would
// skip what lies between.
func TestLateCompleted_CompletedSnapshotMovesOnlyAZeroJump(t *testing.T) {
	for _, tc := range []struct {
		name               string
		full, zero, atAsOf bool
	}{
		{"full snapshot over nothing finished", true, true, true},
		{"full snapshot over a checkpoint", true, false, false},
		{"timed recovery over nothing finished", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			f.close(2)
			f.snapshotCompleteReceived(1, pre, req.requestID)
			f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
			l := laneOf(f, 1, pre)
			if len(l.jumps) == 0 {
				t.Fatal("setup: the given up recovery left no jump")
			}
			kept := len(l.jumps) - 1
			if tc.zero {
				l.jumps[kept].from = time.Time{}
			}
			want := l.jumps[kept].from
			before := l.jumps[kept].before
			f.unsubscribed(pre)
			f.advance(10 * time.Millisecond)
			next := f.lastSnapshot(pre)
			a := f.m.byID[pre].active
			if next.requestID == req.requestID || a == nil {
				t.Fatal("setup: the producer's own gap is not asked for")
			}
			a.after = x
			if tc.full {
				a.after = time.Time{}
			}
			if tc.atAsOf {
				want = a.asOf
			}
			f.complete(next, 1)
			if got := l.jumps[kept].from; !got.Equal(want) {
				t.Fatalf("the jump is from %s, want %s", fmtTime(got), fmtTime(want))
			}
			expect(t, l.jumps[kept].before.Equal(before), true, "where a lost queue starts is unchanged")
		})
	}
}

// TestLateCompleted_ResetsOfTheNetMoveOn: a session that stays slow is reset by the safety net
// again and again, and each recovery after a reset completes while it is late. The recovery the
// net asks for before a reset is given up by it, which is no reason to repeat its start once
// more: the starts move on. The first one is asked from three times, as the session handled
// nothing on time between the first two and is late from there both times.
func TestLateCompleted_ResetsOfTheNetMoveOn(t *testing.T) {
	f := &netFeed{feed: newFeedWith(t, defaultSettings(), 600)}
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	starts := make([]time.Time, 0, 6)
	for round := range 6 {
		resets := len(f.out.resets)
		if f.stale(1, oldAge, 30*time.Minute, f.untilAsked(f.calls())) < 0 {
			t.Fatalf("round %d: the net asked for nothing", round)
		}
		f.accept(f.lastSnapshot(pre))
		f.accept(f.lastSnapshot(live))
		if len(f.out.resets) != resets+1 {
			t.Fatalf("round %d: %d resets, want %d", round, len(f.out.resets), resets+1)
		}
		f.resetDone()
		follow := f.lastSnapshot(pre)
		starts = append(starts, follow.after)
		f.advance(time.Second)
		f.live(1, pre, lateBy)
		f.complete(follow, 1)
		f.complete(f.lastSnapshot(live), 1)
		if !laneOf(f.feed, 1, pre).lateSet {
			t.Fatalf("round %d: setup: the lane is not late", round)
		}
	}
	for i := 3; i < len(starts); i++ {
		if !starts[i].After(starts[i-1]) {
			t.Errorf("round %d starts %s, not after %s of the round before", i, fmtTime(starts[i]), fmtTime(starts[i-1]))
		}
	}
}

// TestLateCompleted_RefusedRepeatIsAskedAgain: the recovery that repeats a start is refused, twice.
// The gap keeps the start: it is asked from again, and the resume point does not move past it
// until a recovery from it completes.
func TestLateCompleted_RefusedRepeatIsAskedAgain(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	f.live(1, pre, 40*time.Second)
	f.complete(req, 1, 2)
	if !f.bothTake(300, -1, func() bool { return f.lastSnapshot(pre).requestID != req.requestID }) {
		t.Fatal("setup: the start is not repeated")
	}
	for range 2 {
		repeat := f.lastSnapshot(pre)
		expectTime(t, repeat.after, x, "the repeat")
		f.m.answered(repeat.requestID, errors.New("503"))
		at, ok := f.m.resumePoint(f.m.byID[pre])
		expect(t, ok, true, "a resume point after the refusal")
		expectTime(t, at, x, "the resume point after the refusal")
		if !f.bothTake(300, -1, func() bool { return f.lastSnapshot(pre).requestID != repeat.requestID }) {
			t.Fatal("the refused repeat is not asked for again")
		}
	}
	last := f.lastSnapshot(pre)
	expectTime(t, last.after, x, "the repeat after two refusals")
	f.complete(last, 1, 2)
	at, ok := f.m.resumePoint(f.m.byID[pre])
	expect(t, ok && at.After(x), true, "the resume point moved on after the repeat completed")
}

// TestLateCompleted_AnotherRecoveryLeavesALateSessionItsStart: two late sessions hold the start x
// of a completed recovery. Another recovery from x, for session 2's gap, completes while session
// 1 is still late, or once it is on time again: session 1 asks from x for itself, once.
func TestLateCompleted_AnotherRecoveryLeavesALateSessionItsStart(t *testing.T) {
	for _, onTime := range []bool{false, true} {
		t.Run(map[bool]string{false: "late at the completion", true: "on time just before it"}[onTime], func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			f.live(1, pre, 40*time.Second)
			f.live(2, pre, 40*time.Second)
			f.complete(req, 1, 2)
			f.advance(10 * time.Millisecond)
			f.live(1, pre, 40*time.Second)
			f.live(2, pre, 0)
			f.m.tick()
			f.unsubscribed(pre)
			f.advance(10 * time.Millisecond)
			second := f.lastSnapshot(pre)
			if second.requestID == req.requestID || second.after.After(x) {
				t.Fatalf("setup: request %d from %s, want one from %s for session 2", second.requestID, fmtTime(second.after), fmtTime(x))
			}
			f.advance(time.Second)
			f.live(1, pre, 40*time.Second)
			f.live(2, pre, 0)
			if onTime {
				f.advance(time.Second)
				f.live(1, pre, 0)
				f.m.tick()
			}
			f.complete(second, 1, 2)
			fromX := 0
			last := second
			for range 300 {
				f.advance(time.Second)
				f.alive(pre)
				f.alive(live)
				f.live(1, pre, 0)
				f.live(2, pre, 0)
				f.m.tick()
				if next := f.lastSnapshot(pre); next.requestID != last.requestID {
					last = next
					if !next.after.After(x) {
						fromX++
					}
					f.complete(next, 1, 2)
				}
			}
			expect(t, fromX, 1, "recoveries from x for session 1")
		})
	}
}

// TestLateCompleted_WhatAGapHandsOn: a recovery that closes a gap hands on the gap's own start, or
// an earlier one that never reached the session. A start asked for again only because a recovery
// from the gap's repeat ended without completing is not handed on.
func TestLateCompleted_WhatAGapHandsOn(t *testing.T) {
	f, x, _ := lanePastARecoveryStart(t)
	tr := f.m.byID[pre]
	l := laneOf(f, 2, pre)
	from := l.gap.from
	earlier := x.Add(-time.Minute)
	repeat := repeatStart{at: x.Add(-10 * time.Second), set: true}
	for _, tc := range []struct {
		name   string
		asked  starts
		repeat repeatStart
		want   time.Time
	}{
		{"its own start", nil, repeatStart{}, from},
		{"an earlier start that never arrived", starts(nil).with(earlier), repeatStart{}, earlier},
		{"the repeat's own recovery given up", starts(nil).with(repeat.at), repeat, from},
		{"a start before the repeat that never arrived", starts(nil).with(earlier).with(repeat.at), repeat, earlier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.gap.asked, l.gap.repeat = tc.asked, tc.repeat
			got := f.m.repeatFor(tr, tr.active)
			expect(t, got.set, true, "a start handed on")
			expectTime(t, got.at, tc.want, "the start handed on")
		})
	}
}

// TestLateCompleted_RecoveryKnowsWhoseStartItRepeats: only a session whose own gap has a start to
// repeat is one the recovery repeats it for, not every session with a gap.
func TestLateCompleted_RecoveryKnowsWhoseStartItRepeats(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	expect(t, len(f.m.byID[pre].active.repeatedFor), 0, "sessions with a start to repeat, for a lost queue")
	f.live(1, pre, 40*time.Second)
	f.complete(req, 1, 2)
	if !f.bothTake(300, -1, func() bool { return f.lastSnapshot(pre).requestID != req.requestID }) {
		t.Fatal("setup: the start is not repeated")
	}
	expectTime(t, f.lastSnapshot(pre).after, x, "setup: the repeat")
	a := f.m.byID[pre].active
	expect(t, a.repeatedFor[sid(1)], true, "repeated for session 1")
	expect(t, a.repeatedFor[sid(2)], false, "repeated for session 2")
}

// TestLateCompleted_RepeatThatTimedOutIsNotHandedOnByAnotherGap: the repeat covers a gap of the
// producer as well and times out, and the retry completes while the session is late. The start was
// the session's, not the producer's gap's: nothing asks from it again.
func TestLateCompleted_RepeatThatTimedOutIsNotHandedOnByAnotherGap(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	f.live(1, pre, 40*time.Second)
	f.complete(req, 1, 2)
	f.close(2)
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.unsubscribed(pre)
	f.advance(time.Second)
	f.alive(pre)
	f.m.tick()
	repeated := f.lastSnapshot(pre)
	expect(t, repeated.requestID != req.requestID, true, "setup: a recovery for the producer's gap")
	expectTime(t, repeated.after, x, "setup: the repeat")
	expect(t, f.m.byID[pre].gap != nil, true, "setup: the producer's gap")
	f.accept(repeated)
	take := func(rounds, since int) bool {
		for range rounds {
			f.clock.advance(time.Second)
			f.alive(pre)
			f.alive(live)
			f.live(1, pre, 0)
			f.m.tick()
			if f.lastSnapshot(pre).requestID != since {
				return true
			}
		}
		return false
	}
	expect(t, take(20000, repeated.requestID), true, "setup: asked again after the timeout")
	retry := f.lastSnapshot(pre)
	expectTime(t, retry.after, x, "setup: the retry")
	f.live(1, pre, 40*time.Second)
	f.complete(retry, 1)
	expect(t, take(300, retry.requestID), true, "asked from the start of the producer's gap")
	expect(t, f.lastSnapshot(pre).after.After(x), true, "the start moved on")
}

// TestLateCompleted_GapKeepsOnlyAStartItNeeds: a gap asks again from where a recovery that ended
// without completing asked from, unless that is before all the gap itself asks for.
func TestLateCompleted_GapKeepsOnlyAStartItNeeds(t *testing.T) {
	_, x, _ := lanePastARecoveryStart(t)
	from := x.Add(time.Minute)
	a := &active{after: x}
	full := &active{}
	for _, tc := range []struct {
		name string
		g    gap
		a    *active
		want bool
	}{
		{"before its own start", gap{from: from}, a, true},
		{"its own start", gap{from: x}, a, false},
		{"after its own start, from the window's edge", gap{from: x.Add(-time.Second)}, a, false},
		{"its start to repeat", gap{from: from, repeat: repeatStart{at: x, set: true}}, a, false},
		{"before its start to repeat", gap{from: from, repeat: repeatStart{at: x.Add(time.Second), set: true}}, a, true},
		{"a start it asks for again", gap{from: from, asked: starts(nil).with(x)}, a, false},
		{"before a start it asks for again", gap{from: from, asked: starts(nil).with(x.Add(time.Second))}, a, true},
		{"the start before the client's new one", gap{from: from, reseededBy: a}, a, false},
		{"a full snapshot", gap{from: from}, full, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, tc.g.askedForAnother(tc.a), tc.want, "asked for another gap")
		})
	}
}

// TestLateCompleted_StartThatLeftTheWindowIsRepeatedFromTheEdge: the producer sends no alive for
// longer than its window, so the gap is recovered from the window's edge. Two sessions are late
// at its completion, and the start both have to repeat leaves the window a moment later. The
// recovery session 2 repeats it with completes while session 1 is still late, or once it is on
// time again. Session 1 asks once for the part still inside the window, not from its own late
// start.
func TestLateCompleted_StartThatLeftTheWindowIsRepeatedFromTheEdge(t *testing.T) {
	for _, tc := range []struct {
		name string
		ages []time.Duration // of what session 1 takes during session 2's recovery
	}{
		{"late at the completion", []time.Duration{40 * time.Second}},
		{"on time just before it", []time.Duration{40 * time.Second, 0}},
		{"on time, late and on time before it", []time.Duration{0, 40 * time.Second, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := windowFeed(t, 10, 1, 2)
			for range 12 * 60 {
				f.advance(time.Second)
				f.alive(live)
				f.live(1, pre, 0)
				f.live(2, pre, 0)
			}
			f.alive(pre)
			f.advance(10 * time.Millisecond)
			first := f.lastSnapshot(pre)
			expect(t, first.after.After(lowOf(f, pre)), true, "setup: the recovery asks from inside the window")
			expect(t, first.after.Sub(lowOf(f, pre)) <= time.Minute, true, "setup: the recovery asks from the window's edge")
			take := func(age1, age2 time.Duration) {
				f.advance(time.Second)
				f.alive(pre)
				f.alive(live)
				f.live(1, pre, age1)
				f.live(2, pre, age2)
				f.m.tick()
			}
			take(40*time.Second, 40*time.Second)
			f.complete(first, 1, 2)
			for _, n := range []int{1, 2} {
				l := laneOf(f, n, pre)
				expect(t, l.lateSet && l.lateFrom.After(first.after.Add(5*time.Minute)), true, "setup: late from after the outage")
				expectTime(t, l.repeat.at, first.after, "setup: the start to repeat")
			}
			for range 120 {
				take(40*time.Second, 40*time.Second)
			}
			expect(t, lowOf(f, pre).After(first.after), true, "setup: the start to repeat has left the window")
			take(40*time.Second, 0)
			f.unsubscribed(pre)
			f.advance(10 * time.Millisecond)
			second := f.lastSnapshot(pre)
			expect(t, second.requestID != first.requestID, true, "setup: session 2 repeats the start")
			expect(t, second.after.Sub(lowOf(f, pre)) <= time.Minute, true, "setup: from the window's edge")
			for _, age := range tc.ages {
				take(age, 0)
			}
			f.complete(second, 1, 2)
			var asked []time.Time
			last := second
			for range 300 {
				take(0, 0)
				if next := f.lastSnapshot(pre); next.requestID != last.requestID {
					last = next
					asked = append(asked, next.after)
					// asked from where session 2's recovery did, or from the edge once that has left
					edge := lowOf(f, pre).Add(time.Minute)
					if len(asked) == 1 && next.after.After(second.after) && next.after.After(edge) {
						t.Fatalf("session 1 asks from %s, want no later than %s or the window's edge %s",
							fmtTime(next.after), fmtTime(second.after), fmtTime(edge))
					}
					f.complete(next, 1, 2)
				}
			}
			expect(t, len(asked), 1, "recoveries for session 1")
		})
	}
}

// TestLateCompleted_GivenUpRecoveryCappedAtTheProducersClockIsAskedAgain: the producer's clock
// steps back behind the session's checkpoint, so the recovery of a lost queue asks from the
// producer's now, before the checkpoint. It is given up or times out: the next one asks from no
// later, not from the checkpoint the clock has passed again.
func TestLateCompleted_GivenUpRecoveryCappedAtTheProducersClockIsAskedAgain(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "given up", true: "timed out"}[timeout], func(t *testing.T) {
			f := windowFeed(t, 60, 1)
			f.live(1, pre, 0)
			checkpoint := laneOf(f, 1, pre).checkpoint
			behind := func() {
				at := f.now().Add(-30 * time.Second)
				f.m.alive(pre, at, at, f.stamp(), true)
			}
			f.advance(time.Second)
			behind()
			before := f.lastSnapshot(pre)
			f.lost(1)
			f.reopened(1)
			behind()
			f.advance(10 * time.Millisecond)
			capped := f.lastSnapshot(pre)
			expect(t, capped.requestID != before.requestID, true, "setup: a recovery of the lost queue")
			expect(t, capped.after.Before(checkpoint), true, "setup: it asks from the producer's now, before the checkpoint")
			f.accept(capped)
			if !timeout {
				f.advance(time.Minute)
				f.m.giveUp(f.m.byID[pre], f.m.mono(), "test", false)
			}
			for i := 0; i < 1500 && f.lastSnapshot(pre).requestID == capped.requestID; i++ {
				f.advance(time.Second)
				behind()
			}
			retry := f.lastSnapshot(pre)
			expect(t, retry.requestID != capped.requestID, true, "asked again")
			expectTime(t, retry.after, capped.after, "the next recovery's start")
		})
	}
}

// TestLateCompleted_GapThatTookALateStartKeepsWhatIsLeftToRepeat: a gap opened by an enable took
// the start to repeat of a late lane while a recovery was in flight. The completion leaves it the
// start, or the part still inside the window, unless the recovery was asked for with it.
func TestLateCompleted_GapThatTookALateStartKeepsWhatIsLeftToRepeat(t *testing.T) {
	for _, tc := range []struct {
		name  string
		own   bool
		after time.Duration // where the recovery asked from, from x
		left  bool
	}{
		{"its own recovery", true, 0, false},
		{"its own recovery, from the window's edge", true, 10 * time.Second, false},
		{"another session's recovery", false, 0, true},
		{"another session's recovery, from the window's edge", false, 10 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, x, _ := lanePastARecoveryStart(t)
			tr, l := f.m.byID[pre], laneOf(f, 1, pre)
			a := tr.active
			a.after = x.Add(tc.after)
			a.beforeWindow, a.netAfter = true, a.after
			a.seen[sid(1)], a.repeatedFor[sid(1)] = true, tc.own
			l.gap = &gap{from: x.Add(time.Minute), asked: starts{a.after}, repeat: repeatStart{at: x, set: true}, lateOver: a}
			f.m.settleDeferredZero(tr, a, false, repeatStart{})
			expect(t, l.gap.repeat.set, tc.left, "the gap has a start to repeat")
			if tc.left {
				expectTime(t, l.gap.repeat.at, a.after, "the gap's start to repeat")
			}
		})
	}
}
