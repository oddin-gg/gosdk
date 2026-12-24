package recovery

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Breaker tests for the window clamp of a start asked again (oldestAskedGap, after) and the
// kept starts of a late delivery judged after a completion (judge).

// windowFeed is a started feed with window minutes, session 1 up and the live producer's
// recoveries complete, with the clock moved a little so the alives are fresh.
func windowFeed(t *testing.T, window int, sessions ...int) *feed {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), window)
	for _, n := range sessions {
		f.open(n, all)
	}
	f.startFeed()
	f.bothUp(sessions...)
	f.runWithAlives(10 * time.Second)
	return f
}

func lowOf(f *feed, p int) time.Time {
	tr := f.m.byID[p]
	return tr.earliestNow(f.stamp()).Add(-time.Duration(tr.producer.StatefulRecoveryWindowInMinutes()) * time.Minute)
}

// A start asked again before the window, a gap's own start inside it, a re-issue after a
// refusal (track.refused): the request is never before the window's start (the API refuses
// it), never later than the start inside the window, and an inside start asked again is kept.
// With an alive delayed in transit the earliest and latest window boundaries differ: the first
// request keeps an asked start between them, and after a refusal the retry asks from the latest
// boundary plus the margin, judged at the latest boundary.
func TestBreakerWindowLate_RefusedReissueKeepsInsideStartsAndStaysInTheWindow(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%v", refused), func(t *testing.T) {
			f := windowFeed(t, 60, 1)
			tr := f.m.byID[live]
			now := f.now()
			f.m.alive(live, now.Add(-30*time.Second), now.Add(-30*time.Second), f.stamp(), true) // delayed by 30s
			from := now.Add(-5 * time.Minute)
			asked := now.Add(-60*time.Minute - 15*time.Second)
			earliestLow := tr.earliestNow(f.stamp()).Add(-time.Hour)
			latestLow := tr.latestNow(f.stamp()).Add(-time.Hour)
			if !asked.After(earliestLow) || !asked.Before(latestLow) {
				t.Fatalf("setup: asked %s is not between the earliest window start %s and the latest %s", fmtTime(asked), fmtTime(earliestLow), fmtTime(latestLow))
			}
			tr.gap = &gap{from: from, asked: starts(nil).with(asked)}
			tr.refused = refused
			after, judged := f.m.after(tr, f.m.oldestGap(tr))
			if after.Before(earliestLow) {
				t.Fatalf("asked from %s, before the window's start %s", fmtTime(after), fmtTime(earliestLow))
			}
			if after.After(from) {
				t.Fatalf("asked from %s, later than the gap's own start %s", fmtTime(after), fmtTime(from))
			}
			if refused {
				expectTime(t, after, latestLow.Add(edgeMargin(tr)), "the retry asks from the latest window's start plus the margin")
				expectTime(t, judged, latestLow, "judged at the latest window's start")
			} else {
				expectTime(t, after, asked, "the first request keeps the asked start inside the earliest window")
				expectTime(t, judged, asked, "judged at the same start")
			}
		})
	}
}

// Short windows: the margin is a quarter of the window; a start asked again that left the
// window goes to the edge plus that margin, never past a start inside the window of any gap.
func TestBreakerWindowLate_ShortWindowsClampToTheEdgeAndNeverPastAnInsideStart(t *testing.T) {
	for _, w := range []int{1, 2, 3, 4, 5, 8} {
		t.Run(fmt.Sprintf("window=%d", w), func(t *testing.T) {
			f := windowFeed(t, w, 1)
			tr := f.m.byID[live]
			win := time.Duration(w) * time.Minute
			now := f.now()
			// the producer's gap: own start in the last quarter of the window, asks again
			// for a start two windows back
			tr.gap = &gap{from: now.Add(-win / 8), asked: starts(nil).with(now.Add(-2 * win))}
			// a lane's gap that began in the middle of the window
			inside := now.Add(-win / 2)
			l := laneOf(f, 1, live)
			l.gap = &gap{from: inside}
			low := lowOf(f, live)
			after, judged := f.m.after(tr, f.m.oldestGap(tr))
			if after.Before(low) {
				t.Fatalf("asked from %s, before the window's start %s", fmtTime(after), fmtTime(low))
			}
			want := earlierOf(low.Add(edgeMargin(tr)), inside)
			expectTime(t, after, want, "the edge plus the margin, or the earliest inside start")
			expectTime(t, judged, low, "judged at the window's start")
		})
	}
}

// A full snapshot among the starts asked again wins over timed ones, whichever gap holds it,
// and the published point is the zero time.
func TestBreakerWindowLate_FullSnapshotAmongAskedStartsAsksFullAndPublishesZero(t *testing.T) {
	for _, where := range []string{"gap", "rewind", "lane"} {
		t.Run(where, func(t *testing.T) {
			f := windowFeed(t, 60, 1)
			tr := f.m.byID[live]
			now := f.now()
			g := &gap{from: now.Add(-5 * time.Minute), asked: starts(nil).with(now.Add(-61 * time.Minute)).with(time.Time{})}
			switch where {
			case "gap":
				tr.gap = g
			case "rewind":
				tr.rewind = g
			default:
				laneOf(f, 1, live).gap = g
			}
			after, judged := f.m.after(tr, f.m.oldestGap(tr))
			expect(t, after.IsZero() && judged.IsZero(), true, "a full snapshot is asked for")
			point, ok := f.resume(live)
			expect(t, ok && point.IsZero(), true, "the point is the zero time")
		})
	}
}

// A randomised check of the two invariants over the state of gaps: the request is never
// later than a start inside the window of any gap (from or asked again), a full snapshot
// wins, a start before the window gives the edge plus the margin at most, the request never
// goes before the window's start, and the resume point is never later than any start a gap
// owes.
func TestBreakerWindowLate_RandomGapsRequestAndPointInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(6148))
	clampedWithInside, clampedOnly, allInside, fulls := 0, 0, 0, 0
	for i := 0; i < 400; i++ {
		w := []int{2, 4, 10, 60}[rng.Intn(4)]
		f := windowFeed(t, w, 1, 2)
		tr := f.m.byID[live]
		win := time.Duration(w) * time.Minute
		now := f.now()
		low := lowOf(f, live)
		rnd := func() time.Time {
			// from two windows back to a little before now, in seconds
			back := time.Duration(rng.Int63n(int64(2*win/time.Second))) * time.Second
			return now.Add(-back)
		}
		mk := func() *gap {
			g := &gap{from: rnd()}
			for range rng.Intn(3) {
				g.asked = g.asked.with(rnd())
			}
			if rng.Intn(15) == 0 {
				g.asked = g.asked.with(time.Time{})
			}
			return g
		}
		var gaps []*gap
		if rng.Intn(2) == 0 {
			tr.gap = mk()
			gaps = append(gaps, tr.gap)
		}
		if rng.Intn(4) == 0 {
			tr.rewind = mk()
			gaps = append(gaps, tr.rewind)
		}
		for _, n := range []int{1, 2} {
			if rng.Intn(2) == 0 {
				g := mk()
				laneOf(f, n, live).gap = g
				gaps = append(gaps, g)
			}
		}
		if len(gaps) == 0 {
			continue
		}
		full := false
		minInside, anyOutside, inside := time.Time{}, false, false
		minStart := time.Time{}
		consider := func(at time.Time) {
			if minStart.IsZero() || at.Before(minStart) {
				minStart = at
			}
			if at.Before(low) {
				anyOutside = true
				return
			}
			if !inside || at.Before(minInside) {
				minInside, inside = at, true
			}
		}
		for _, g := range gaps {
			if g.asked.fullSnapshot() {
				full = true
			}
			consider(g.from)
			if at, ok := g.asked.earliestTimed(); ok {
				consider(at)
				for _, a := range g.asked {
					if !a.IsZero() {
						consider(a)
					}
				}
			}
		}
		switch {
		case full:
			fulls++
		case anyOutside && inside:
			clampedWithInside++
		case anyOutside:
			clampedOnly++
		default:
			allInside++
		}
		desc := fmt.Sprintf("iteration %d window %d", i, w)
		after, _ := f.m.after(tr, f.m.oldestGap(tr))
		if full {
			if !after.IsZero() {
				t.Fatalf("%s: a full snapshot is owed but the request asks from %s", desc, fmtTime(after))
			}
		} else {
			if after.Before(low) {
				t.Fatalf("%s: asked from %s, before the window start %s", desc, fmtTime(after), fmtTime(low))
			}
			if inside && after.After(minInside) {
				t.Fatalf("%s: asked from %s, later than the start %s inside the window", desc, fmtTime(after), fmtTime(minInside))
			}
			if anyOutside && after.After(low.Add(edgeMargin(tr))) {
				t.Fatalf("%s: a start before the window is owed but the request asks from %s, past the edge margin %s", desc, fmtTime(after), fmtTime(low.Add(edgeMargin(tr))))
			}
		}
		point, ok := f.resume(live)
		if !ok {
			t.Fatalf("%s: no point", desc)
		}
		if !full && point.After(minStart) && !point.IsZero() {
			// the point is capped at the producer's now only
			if capped := f.m.capped(tr, minStart); point.After(capped) {
				t.Fatalf("%s: the point %s is later than the earliest owed start %s", desc, fmtTime(point), fmtTime(minStart))
			}
		}
	}
	t.Logf("cases: clamped with an inside start %d, clamped only %d, all inside %d, full snapshot %d", clampedWithInside, clampedOnly, allInside, fulls)
	if clampedWithInside < 30 || clampedOnly < 10 || allInside < 10 || fulls < 5 {
		t.Errorf("the random states do not cover the cases: %d %d %d %d", clampedWithInside, clampedOnly, allInside, fulls)
	}
}

// ---- late deliveries judged after a completion

// A late alive held behind a message not reported yet, taken before a completion that asked
// from x (before the lane's checkpoint), is judged at the settle: the late start keeps x and the
// point is no later than x. Between the completion and the settle the point is read too.
func TestBreakerWindowLate_HeldLateAliveTakenBeforeACompletionKeepsItsStart(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "setup: held, not judged")
	f.advance(time.Second)
	f.complete(req, 1, 2)
	mid, _ := f.resume(pre)
	f.advance(time.Second)
	f.live(1, pre, 0)
	expect(t, l.lateSet, true, "judged at the settle")
	expect(t, l.repeat.set && l.repeat.at.Equal(x), true, "the late start keeps the recovery's start to repeat")
	end, _ := f.resume(pre)
	expect(t, end.After(x), false, "the point after the settle is no later than the start owed")
	if mid.After(x) {
		t.Errorf("between the completion and the settle the point is %s, later than the start %s the held alive will owe", fmtTime(mid), fmtTime(x))
	}
}

// A held late alive taken before a completion from x (x earlier than the lane's checkpoint c):
// the published point is no later than x while the alive is held, and a loss of the queue before
// the settle keeps c as the loss gap's raw start, not x.
func TestBreakerWindowLate_HeldLateAliveLostBeforeSettleKeepsTheCheckpoint(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	l := laneOf(f, 1, pre)
	c := l.checkpoint
	if !c.After(x) {
		t.Fatalf("setup: the checkpoint %s is not after the recovery's start %s", fmtTime(c), fmtTime(x))
	}
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
	expect(t, len(l.held), 1, "setup: held, not judged")
	f.advance(time.Second)
	f.complete(req, 1, 2)
	point, _ := f.resume(pre)
	if point.After(x) {
		t.Errorf("the published point %s is later than the start %s the held alive will owe", fmtTime(point), fmtTime(x))
	}
	f.lost(1)
	if l.gap == nil || !l.gap.from.Equal(c) {
		t.Errorf("the loss gap starts at %v, want the checkpoint %s (not the completion's start %s)", l.gap, fmtTime(c), fmtTime(x))
	}
	if l.gap != nil && !containsTime(l.gap.asked, x) {
		t.Errorf("the loss gap's asked starts %v do not hold the completion's start %s", l.gap.asked, fmtTime(x))
	}
	afterLoss, ok := f.resume(pre)
	if !ok {
		t.Errorf("no point is published after the loss")
	}
	if afterLoss.After(x) {
		t.Errorf("the published point %s is later than the start %s the loss gap asks again", fmtTime(afterLoss), fmtTime(x))
	}
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	next := f.lastSnapshot(pre)
	if next.requestID == req.requestID {
		t.Fatalf("no recovery was asked after the loss")
	}
	if next.after.After(x) {
		t.Errorf("the next request asks from %s, later than the completion's start %s", fmtTime(next.after), fmtTime(x))
	}
}

// A held late alive, then a full snapshot completes after its take, before the settle: the
// completion settles the zero the late start held, and the published point is timed.
func TestBreakerWindowLate_HeldLateAliveBeforeAFullSnapshotCompletionPublishesTimed(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	expect(t, first.after.IsZero(), true, "setup: a full snapshot")
	f.runWithAlives(30 * time.Second)
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	l := laneOf(f, 1, pre)
	expect(t, len(l.held), 1, "setup: held, not judged")
	f.advance(time.Second)
	checkpoint := l.checkpoint
	f.complete(first, 1)
	expect(t, len(l.held), 1, "setup: still held after the completion")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.IsZero(), false, "the published point is timed, not the zero time")
	expect(t, point.After(checkpoint), false, "the published point is after the checkpoint before the completion")
}

// A held late alive taken before a full snapshot completes, with the lane's checkpoint already
// non-zero: the completion's jump holds no zero, and the published point is timed.
func TestBreakerWindowLate_HeldLateAliveBeforeAFullSnapshotCompletionWithACheckpointPublishesTimed(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	expect(t, first.after.IsZero(), true, "setup: a full snapshot")
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	l := laneOf(f, 1, pre)
	if l.checkpoint.IsZero() {
		t.Fatalf("setup: the lane has no checkpoint")
	}
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	expect(t, len(l.held), 1, "setup: held, not judged")
	f.advance(time.Second)
	checkpoint := l.checkpoint
	f.complete(first, 1)
	expect(t, len(l.held), 1, "setup: still held after the completion")
	tr := f.m.byID[pre]
	expect(t, f.m.owesFullSnapshot(tr), false, "the lane does not owe the full snapshot held by the completion's jump")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.IsZero(), false, "the published point is timed, not the zero time")
	expect(t, point.After(checkpoint), false, "the published point is after the checkpoint before the completion")
}

// Control: a held late alive taken AFTER a timed completion (x before the lane's checkpoint):
// the completion's jump lies at or before the take, so it does not lower the published point
// and does not make a full snapshot owed; a loss before the settle keeps x in the loss gap's
// asked starts until a take after the completion prunes the jump.
func TestBreakerWindowLate_HeldLateAliveTakenAfterATimedCompletionKeepsXInTheLossGapUntilATake(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	f.advance(time.Second)
	f.complete(req, 1, 2)
	f.advance(time.Millisecond)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
	l := laneOf(f, 1, pre)
	tr := f.m.byID[pre]
	expect(t, len(l.held), 1, "setup: held, not judged")
	expect(t, l.lateSet, false, "setup: held, not judged")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	if !point.After(x) {
		t.Errorf("the published point %s is lowered to the completion's start %s", fmtTime(point), fmtTime(x))
	}
	expect(t, f.m.owesFullSnapshot(tr), false, "no full snapshot is owed")
	f.lost(1)
	if l.gap == nil {
		t.Fatalf("setup: the loss opened no gap")
	}
	// a loss before the lane took anything after the completion keeps its start whatever the
	// take: a delivery taken before it may still wait among the samples (a repeat, never a skip)
	if !containsTime(l.gap.asked, x) {
		t.Errorf("the loss gap's asked starts %v miss the completion's start %s", l.gap.asked, fmtTime(x))
	}
}

// resetAsked before a queue loss keeps the start of a timed completion whose start precedes the
// lane's checkpoint only when the completion was handled after the held alive's take: the loss
// gap may still hold its replay then, while one at or before the take was handled before it.
func TestBreakerWindowLate_ResetAskedKeepsACompletionAfterAHeldAliveTakeOnly(t *testing.T) {
	cases := []struct {
		name      string
		afterTake bool
		beforeBy  time.Duration
	}{
		{"after the take", true, 0},
		{"at the take", false, 0},
		{"before the take", false, time.Millisecond},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			l := laneOf(f, 1, pre)
			if !l.checkpoint.After(x) {
				t.Fatalf("setup: the checkpoint %s is not after the recovery's start %s", fmtTime(l.checkpoint), fmtTime(x))
			}
			at := f.now().Add(-25 * time.Second)
			take := func() {
				taken := f.stamp()
				f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
			}
			if c.afterTake {
				take()
				f.advance(time.Second)
				f.complete(req, 1, 2)
			} else {
				f.advance(time.Second)
				f.complete(req, 1, 2)
				if c.beforeBy > 0 {
					f.advance(c.beforeBy)
				}
				at = f.now().Add(-25 * time.Second)
				take()
			}
			if len(l.held) != 1 {
				t.Fatalf("setup: the late alive is not held: %+v", l.held)
			}
			asked := f.m.resetAsked(f.m.byID[pre], f.m.session(sid(1)), l)
			if got := containsTime(asked, x); got != c.afterTake {
				t.Errorf("resetAsked starts %v contain the completion's start %s = %v, want %v", asked, fmtTime(x), got, c.afterTake)
			}
		})
	}
}

// Control: a held late alive taken AFTER a full snapshot completion (the lane's checkpoint
// already non-zero): the completion's jump lies at or before the take, so no full snapshot is
// owed and the published point is not the zero time.
func TestBreakerWindowLate_HeldLateAliveTakenAfterAFullSnapshotCompletionOwesNoZero(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	expect(t, first.after.IsZero(), true, "setup: a full snapshot")
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	l := laneOf(f, 1, pre)
	if l.checkpoint.IsZero() {
		t.Fatalf("setup: the lane has no checkpoint")
	}
	f.complete(first, 1)
	f.advance(time.Millisecond)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
	tr := f.m.byID[pre]
	expect(t, len(l.held), 1, "setup: held, not judged")
	expect(t, f.m.owesFullSnapshot(tr), false, "a full snapshot completed before the take is not owed")
	point, ok := f.resume(pre)
	expect(t, ok, true, "a point is published")
	expect(t, point.IsZero(), false, "the published point is not the zero time")
}

// A late processed sample taken before a timed completion, still unhandled when the queue is
// lost: the sample is of the dead generation and is never judged, so the loss keeps the
// completion's start x in the gap's asked starts, though the lane's checkpoint c is past x.
// The gap's raw start stays c, the published point is no later than x, and the next request
// asks from no later than x. Control: once the lane has taken a sample after the completion
// (the jump pruned), a loss keeps no start of that completion.
func TestBreakerWindowLate_LossBeforeAnUnhandledLateSampleKeepsTheCompletionStart(t *testing.T) {
	for _, control := range []bool{false, true} {
		t.Run(fmt.Sprintf("control=%v", control), func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			l := laneOf(f, 1, pre)
			c := l.checkpoint
			if !c.After(x) {
				t.Fatalf("setup: the checkpoint %s is not after the recovery's start %s", fmtTime(c), fmtTime(x))
			}
			taken := f.stamp()
			at := f.now().Add(-25 * time.Second)
			f.advance(time.Second)
			f.complete(req, 1, 2)
			wantFrom := c
			if control {
				f.advance(time.Second)
				f.live(1, pre, 0)
				if len(l.jumps) != 0 {
					t.Fatalf("setup: the jump is not pruned after a take past the completion: %+v", l.jumps)
				}
				wantFrom = l.checkpoint
			}
			f.lost(1)
			if !control {
				f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
				expect(t, l.lateSet, false, "the stale sample is of the dead generation and is not judged")
			}
			if l.gap == nil {
				t.Fatalf("setup: the loss opened no gap")
			}
			if !l.gap.from.Equal(wantFrom) {
				t.Errorf("the loss gap starts at %s, want the checkpoint %s", fmtTime(l.gap.from), fmtTime(wantFrom))
			}
			if control {
				if containsTime(l.gap.asked, x) {
					t.Errorf("the loss gap's asked starts %v hold the completion's start %s", l.gap.asked, fmtTime(x))
				}
				return
			}
			if !containsTime(l.gap.asked, x) {
				t.Errorf("the loss gap's asked starts %v do not hold the completion's start %s", l.gap.asked, fmtTime(x))
			}
			point, ok := f.resume(pre)
			if !ok {
				t.Errorf("no point is published after the loss")
			}
			if point.After(x) {
				t.Errorf("the published point %s is later than the completion's start %s", fmtTime(point), fmtTime(x))
			}
			f.reopened(1)
			f.advance(10 * time.Millisecond)
			next := f.lastSnapshot(pre)
			if next.requestID == req.requestID {
				t.Fatalf("no recovery was asked after the loss")
			}
			if next.after.After(x) {
				t.Errorf("the next request asks from %s, later than the completion's start %s", fmtTime(next.after), fmtTime(x))
			}
		})
	}
}

// A held late alive taken as the first take after a clamped completion carries the checkpoint
// and asked start of that completion in h.jumped. When a delivery of the other producer taken
// after the completion settles through it, the jump is pruned while the alive is still held;
// the resume point and a loss of the queue before the alive is judged must still keep the
// saved checkpoint and start.
func TestBreakerWindowLate_HeldLateAliveKeepsItsSavedClampedJump(t *testing.T) {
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
	lLive := laneOf(f, 1, live)
	c0 := lLive.checkpoint
	reqLive := f.lastSnapshot(live)
	reqPre := f.lastSnapshot(pre)
	if reqLive.after.IsZero() || !reqLive.after.After(c0) {
		t.Fatalf("setup: the recovery of live is %s, not clamped past the checkpoint %s", fmtTime(reqLive.after), fmtTime(c0))
	}
	f.complete(reqPre, 1)
	f.complete(reqLive, 1)
	f.advance(time.Millisecond)
	t3 := f.stamp()
	f.advance(time.Millisecond)
	t2 := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), live, at, at, t2, true, true)
	if len(lLive.held) != 1 {
		t.Fatalf("setup: the late alive is not held: %+v", lLive.held)
	}
	h := lLive.held[0]
	if !h.jumped.set || !h.jumped.from.Equal(c0) || !h.jumped.repeat.set || !h.jumped.repeat.at.Equal(reqLive.after) {
		t.Fatalf("setup: the held alive's jumped is %+v, want from %s and repeat %s", h.jumped, fmtTime(c0), fmtTime(reqLive.after))
	}
	preAt := t3.wall
	f.m.processed(sid(1), f.gen(1), pre, preAt, preAt, t3, 0)
	if len(lLive.jumps) != 0 || len(lLive.held) != 1 {
		t.Fatalf("setup: the jump is not pruned while the alive stays held: jumps %+v held %+v", lLive.jumps, lLive.held)
	}
	point, ok := f.resume(live)
	if !ok {
		t.Fatalf("no point is published")
	}
	if point.After(c0) {
		t.Errorf("the published point %s is later than the saved checkpoint %s", fmtTime(point), fmtTime(c0))
	}
	if point.After(reqLive.after) {
		t.Errorf("the published point %s is later than the saved start %s", fmtTime(point), fmtTime(reqLive.after))
	}
	f.lost(1)
	if lLive.gap == nil {
		t.Fatalf("setup: the loss opened no gap")
	}
	if !lLive.gap.from.Equal(c0) {
		t.Errorf("the loss gap starts at %s, want the saved checkpoint %s", fmtTime(lLive.gap.from), fmtTime(c0))
	}
	if !containsTime(lLive.gap.asked, reqLive.after) {
		t.Errorf("the loss gap's asked starts %v do not hold the saved start %s", lLive.gap.asked, fmtTime(reqLive.after))
	}
	afterLoss, ok := f.resume(live)
	if !ok {
		t.Errorf("no point is published after the loss")
	}
	if afterLoss.After(c0) {
		t.Errorf("the published point after the loss %s is later than the saved checkpoint %s", fmtTime(afterLoss), fmtTime(c0))
	}
}

// A timed recovery fails and its start leaves the window before the retry succeeds: the clamped
// retry completes and reaches the session, clearing the expired start from the ended records and
// the lane's owed starts. A later unrelated queue loss then asks from the lane's own start, not
// the window's edge.
func TestBreakerWindowLate_ClampedRetryClearsTheExpiredStartOfAFailedTimedRecovery(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(10 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	first := f.lastSnapshot(live)
	start := first.after
	if start.IsZero() {
		t.Fatalf("setup: a timed recovery was owed but a full snapshot was asked")
	}
	f.refuse(first)
	var clamped snapshotRequest
	for i := 0; i < 1000; i++ {
		f.clock.advance(10 * time.Second)
		f.alive(pre)
		f.alive(live)
		f.sessionAlive(1, pre)
		f.sessionAlive(1, live)
		f.m.tick()
		if f.inFlight(live) == 0 {
			continue
		}
		last := f.lastSnapshot(live)
		low := lowOf(f, live)
		if last.after.After(low) && start.Before(low) {
			clamped = last
			break
		}
		f.refuse(last)
	}
	if clamped.requestID == 0 {
		t.Fatalf("no clamped retry was issued after the start %s left the window", fmtTime(start))
	}
	l := laneOf(f, 1, live)
	if len(l.owed) == 0 {
		t.Fatalf("setup: no expired start was evicted into the lane's owed starts")
	}
	undelivered := false
	for _, e := range f.m.byID[live].ended {
		if e.undelivered[sid(1)] {
			undelivered = true
		}
	}
	if !undelivered {
		t.Fatalf("setup: no ended record holds the session undelivered")
	}
	f.complete(clamped, 1)
	if len(l.owed) != 0 {
		t.Fatalf("the clamped retry left the expired start owed: %v", l.owed)
	}
	for _, e := range f.m.byID[live].ended {
		if e.undelivered[sid(1)] {
			t.Fatalf("ended recovery %d still holds session 1 undelivered past the window", e.requestID)
		}
	}
	// the lane takes something after the completion before the unrelated later loss
	f.runWithAlives(10 * time.Second)
	if len(l.jumps) != 0 {
		t.Fatalf("setup: the lane's take after the completion left jumps %v", l.jumps)
	}
	own := l.checkpoint
	f.lost(1)
	f.reopened(1)
	f.advance(10 * time.Millisecond)
	again := f.lastSnapshot(live)
	if again.requestID == clamped.requestID {
		t.Fatalf("the later loss did not ask for a recovery")
	}
	expectTime(t, again.after, own, "the later loss asks from the lane's own start, not the window's edge")
	if low := lowOf(f, live); again.after.Equal(low.Add(edgeMargin(f.m.byID[live]))) {
		t.Fatalf("the later loss asks from the window's edge %s", fmtTime(again.after))
	}
}

// A gap inside the window that asks again for a start before it: the request is clamped to the
// window's edge, and the warning names the start it asks again for, not the gap's own start.
func TestBreakerWindowLate_ClampOfAStartAskedAgainIsLogged(t *testing.T) {
	f := windowFeed(t, 60, 1)
	tr := f.m.byID[live]
	now := f.now()
	from := now.Add(-5 * time.Minute)
	asked := now.Add(-61 * time.Minute)
	tr.gap = &gap{from: from, asked: starts(nil).with(asked)}
	f.m.gapSeq++
	tr.gap.seq = f.m.gapSeq
	f.logs.take()
	f.m.maybeRequest(tr, f.m.mono())
	r := f.lastSnapshot(live)
	low := lowOf(f, live)
	expectTime(t, r.after, low.Add(edgeMargin(tr)), "clamped to the edge")
	expectLine(t, f.logs.take(), "WARN Recovery "+strconv.Itoa(r.requestID)+" of producer "+strconv.Itoa(live)+
		": the recovery needs to start at "+asked.UTC().Format(time.RFC3339Nano)+
		", before the producer's stateful recovery window of 60 minutes; asking from "+r.after.UTC().Format(time.RFC3339Nano)+
		", no later than the window's start plus a margin, so "+r.after.Sub(asked).String()+
		" of what the producer sent is not recovered, "+low.Sub(asked).String()+" of it from before the window")
}

// A producer whose stateful recovery window is zero never clamps a start: a gap that asks again
// for a start earlier than its own logs no clamp warning.
func TestBreakerWindowLate_NoClampWarningWithAZeroWindow(t *testing.T) {
	f := windowFeed(t, 0, 1)
	tr := f.m.byID[live]
	now := f.now()
	tr.gap = &gap{from: now.Add(-5 * time.Minute), asked: starts(nil).with(now.Add(-10 * time.Minute))}
	f.m.gapSeq++
	tr.gap.seq = f.m.gapSeq
	f.logs.take()
	f.m.maybeRequest(tr, f.m.mono())
	expectTime(t, f.lastSnapshot(live).after, now.Add(-10*time.Minute), "asked from the start the gap asks for again")
	for _, line := range f.logs.take() {
		if strings.Contains(line, "stateful recovery window of 0") || strings.Contains(line, "WARN Recovery") {
			t.Errorf("a zero window logged a clamp warning: %s", line)
		}
	}
}

// An unfinished recovery clamped exactly to the window's start (an expired asked start forces
// the clamp, earliestInWindow == low, so after == netAfter) that one session saw the marker of
// and that ends without completing leaves a clamped jump: the first delivery taken after it,
// late, keeps the old checkpoint and the start asked (low), and the published point does not
// skip past the replay.
func TestBreakerWindowLate_UnfinishedRecoveryClampedExactlyToTheWindowStartKeepsItsStartForALateDelivery(t *testing.T) {
	f := windowFeed(t, 60, 1)
	f.advance(10 * time.Millisecond)
	tr := f.m.byID[live]
	low := lowOf(f, live)
	expired := low.Add(-time.Minute)
	old := low.Add(-2 * time.Minute)
	l := laneOf(f, 1, live)
	l.checkpoint = old
	tr.gap = &gap{from: low, asked: starts(nil).with(expired)}
	f.m.gapSeq++
	tr.gap.seq = f.m.gapSeq
	f.m.maybeRequest(tr, f.m.mono())
	a := tr.active
	if a == nil || !a.after.Equal(a.netAfter) || !a.after.Equal(low) || !a.beforeWindow {
		t.Fatalf("setup: no clamped recovery at the window's start: %+v", a)
	}
	req := f.lastSnapshot(live)
	f.snapshotCompleteReceived(1, live, req.requestID)
	if a := tr.active; a == nil || !a.seen[sid(1)] {
		t.Fatalf("setup: session 1 did not see the marker: %+v", a)
	}
	f.m.failed(tr, tr.active, f.m.mono(), "test", endedTimedOut)
	if len(l.jumps) != 1 || !l.jumps[0].clamped || !l.jumps[0].from.Equal(old) || !containsTime(l.jumps[0].asked, low) {
		t.Fatalf("the unfinished recovery's jump is %+v, want a clamped one from %s asking %s", l.jumps, fmtTime(old), fmtTime(low))
	}
	jumped := l.jumpedBy(f.stamp().mono)
	if !jumped.set || !jumped.from.Equal(old) || !containsTime(jumped.asked, low) {
		t.Fatalf("jumpedBy returned %+v, want from %s and asked %s", jumped, fmtTime(old), fmtTime(low))
	}
	f.advance(time.Second)
	f.live(1, live, 25*time.Second)
	if !l.lateSet {
		t.Fatalf("setup: the first delivery after the unfinished recovery is not late")
	}
	if l.lateFrom.After(low) {
		t.Errorf("the late start is %s, past the recovery's start %s", fmtTime(l.lateFrom), fmtTime(low))
	}
	if !containsTime(l.lateAsked, low) {
		t.Errorf("the late start's asked starts %v miss the recovery's start %s", l.lateAsked, fmtTime(low))
	}
	point, ok := f.resume(live)
	if !ok {
		t.Fatalf("no point is published")
	}
	if !point.Equal(old) {
		t.Errorf("the published point is %s, want the checkpoint %s the unfinished recovery jumped from", fmtTime(point), fmtTime(old))
	}
}

func containsTime(ss starts, at time.Time) bool {
	for _, s := range ss {
		if s.Equal(at) {
			return true
		}
	}
	return false
}

// The same, through the close: the held late alive is judged by settleAtClose and the point
// published at the close is no later than x.
func TestBreakerWindowLate_HeldLateAliveBeforeACompletionIsJudgedAtTheClose(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
	f.advance(time.Second)
	f.complete(req, 1, 2)
	f.m.beginClosing()
	f.m.quietLanesAtClose()
	f.m.publishResumePoints()
	f.m.settleAtClose()
	l := laneOf(f, 1, pre)
	expect(t, len(l.held), 0, "the held alive is judged by the settle at the close")
	expect(t, l.lateSet, true, "the lane is late after the settle")
	expect(t, l.repeat.set && l.repeat.at.Equal(x), true, "the late start keeps the completion's start to repeat")
	fresh, ok := f.m.resumePoint(f.m.byID[pre])
	expect(t, ok, true, "a resume point is computed after the settle")
	if fresh.After(x) {
		t.Errorf("the resume point after the settle is %s, later than the start %s", fmtTime(fresh), fmtTime(x))
	}
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(pre)
	expect(t, ok, true, "a point is published")
	// the point only goes back once the feed is closing: the last published is the lowest
	low := point
	for _, p := range f.out.pointsOf(pre) {
		if p.Before(low) {
			low = p
		}
	}
	if low.After(x) {
		t.Errorf("the point at the close is %s, later than the start %s", fmtTime(low), fmtTime(x))
	}
	if point.After(x) {
		t.Errorf("the last point at the close is %s, later than the start %s", fmtTime(point), fmtTime(x))
	}
}

// Control: a completion handled at the very instant of the take, or before it, is not kept,
// whichever way the delivery reaches the judge (processed, held alive).
func TestBreakerWindowLate_CompletionAtOrBeforeTheTakeIsNotKept(t *testing.T) {
	for _, kind := range []string{"processed", "held alive"} {
		for _, gapMs := range []time.Duration{0, time.Millisecond} {
			t.Run(fmt.Sprintf("%s gap=%v", kind, gapMs), func(t *testing.T) {
				f, x, req := lanePastARecoveryStart(t)
				f.advance(time.Second)
				f.complete(req, 1, 2)
				if gapMs > 0 {
					f.clock.advance(gapMs)
				}
				taken := f.stamp()
				at := f.now().Add(-25 * time.Second)
				f.alive(pre)
				l := laneOf(f, 1, pre)
				if kind == "processed" {
					f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
				} else {
					f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
					f.advance(time.Second)
					f.live(1, pre, 0)
				}
				expect(t, l.lateSet, true, "the delivery is late")
				expect(t, containsTime(l.lateAsked, x), false, "a completion at or before the take is not kept")
				expect(t, l.repeat.set, false, "a completion at or before the take is not repeated")
				point, ok := f.resume(pre)
				expect(t, ok, true, "a point is published")
				expect(t, point.After(x), true, "the point stays past the recovery's start")
			})
		}
	}
}

// A full snapshot completion handled before or after the take: a completed full snapshot is
// never kept as the zero in the late start, and the published point is timed.
func TestBreakerWindowLate_FullSnapshotCompletionIsNotKeptAsZeroBeforeOrAfterTheTake(t *testing.T) {
	for _, after := range []bool{true, false} {
		t.Run(fmt.Sprintf("completionAfterTake=%v", after), func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 60)
			f.open(1, all)
			f.startFeed()
			f.alive(pre)
			f.alive(live)
			first := f.lastSnapshot(pre)
			expect(t, first.after.IsZero(), true, "setup: a full snapshot")
			f.runWithAlives(30 * time.Second)
			checkpoint := laneOf(f, 1, pre).checkpoint
			at := f.now().Add(-25 * time.Second)
			deliver := func() {
				taken := f.stamp()
				f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
			}
			if after {
				deliver()
				f.advance(time.Second)
				f.complete(first, 1)
			} else {
				f.complete(first, 1)
				f.advance(time.Second)
				at = f.now().Add(-25 * time.Second)
				f.alive(pre)
				deliver()
			}
			f.advance(time.Second)
			f.live(1, pre, 0)
			l := laneOf(f, 1, pre)
			expect(t, l.lateSet, true, "the delivery is late")
			expect(t, l.lateAsked.fullSnapshot(), false, "no zero is kept in the late start")
			point, _ := f.resume(pre)
			expect(t, point.IsZero(), false, "the published point is timed")
			expect(t, point.After(checkpoint), false, "the published point is after the checkpoint before the completion")
		})
	}
}

// Two completions of recoveries asked from different starts, one handled before the take and one
// after it: only the later one's start is kept, whether it lies before the lane's checkpoint (kept
// by the new loop alone) or after it. Session 2 takes a live message first (y before lane 1's
// checkpoint) or last (y after it).
func TestBreakerWindowLate_OnlyTheCompletionAfterTheTakeIsKeptWhenTwoCompleted(t *testing.T) {
	for _, laneTwoFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("laneTwoFirst=%v", laneTwoFirst), func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			f.advance(time.Second)
			if laneTwoFirst {
				f.live(2, pre, 0)
				f.advance(5 * time.Second)
				f.live(1, pre, 0)
			} else {
				f.live(1, pre, 0)
				f.advance(5 * time.Second)
				f.live(2, pre, 0)
			}
			f.advance(5 * time.Second)
			y := laneOf(f, 2, pre).checkpoint
			c1 := laneOf(f, 1, pre).checkpoint
			if laneTwoFirst {
				if !y.Before(c1) {
					t.Fatalf("setup: y=%s is not before lane 1's checkpoint %s", fmtTime(y), fmtTime(c1))
				}
			} else if !y.After(c1) {
				t.Fatalf("setup: y=%s is not after lane 1's checkpoint %s", fmtTime(y), fmtTime(c1))
			}
			f.complete(req, 1, 2)
			// session 2 takes a sample after the completion without moving its checkpoint, so
			// the first completion's jump is pruned there: the loss asks from y alone
			f.m.sessionAlive(sid(2), f.gen(2), pre, f.now(), f.now(), f.stamp(), false, false)
			f.advance(time.Second)
			taken := f.stamp()
			at := f.now().Add(-25 * time.Second)
			f.alive(pre)
			f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
			f.advance(time.Second)
			f.lost(2)
			f.reopened(2)
			f.alive(pre)
			f.advance(10 * time.Millisecond)
			req2 := f.lastSnapshot(pre)
			if req2.requestID == req.requestID || !req2.after.Equal(y) {
				t.Fatalf("setup: the second recovery is %s (id %d), want a start at y=%s", fmtTime(req2.after), req2.requestID, fmtTime(y))
			}
			f.advance(time.Second)
			f.complete(req2, 1, 2)
			l := laneOf(f, 1, pre)
			var xAt, yAt time.Duration
			var sawX, sawY bool
			for _, j := range l.jumps {
				if containsTime(j.asked, x) {
					xAt, sawX = j.at, true
				}
				if containsTime(j.asked, y) {
					yAt, sawY = j.at, true
				}
			}
			if !sawX || !sawY || xAt > taken.mono || yAt <= taken.mono {
				t.Fatalf("setup: the two completions' jumps do not straddle the take %v: x=%v (%v) y=%v (%v) jumps %+v",
					taken.mono, sawX, xAt, sawY, yAt, l.jumps)
			}
			f.advance(time.Second)
			f.live(1, pre, 0)
			expect(t, l.lateSet, true, "the delivery is late")
			if !l.repeat.set || !l.repeat.at.Equal(y) {
				t.Errorf("the second completion's start %s is not kept: %+v (lateFrom %s)", fmtTime(y), l.repeat, fmtTime(l.lateFrom))
			}
			point, _ := f.resume(pre)
			if point.After(y) {
				t.Errorf("the point %s is later than the start %s owed", fmtTime(point), fmtTime(y))
			}
		})
	}
}

// ---- the safety net and a start that stays owed

// A lane that owes a start that has left the window (the rewind's, kept to repeat while the
// lane stays late) must not keep the net off for good: a queue that stays stale for a long time
// is reset eventually, or at least the producer is not held down by it. Several episodes of
// staleness are run after the rewind's recovery completed; every one is checked for a reset,
// and the producer's status for being down.
func TestBreakerWindowLate_AStaleStartThatLeftTheWindowDoesNotVetoEveryResultingReset(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	rewind := pn.Add(-55 * time.Minute)
	f.m.rewind(pre, rewind, f.stamp())
	before := f.calls()
	f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before))
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(preReq)
	f.accept(liveReq)
	f.snapshotComplete(1, pre, preReq.requestID)
	f.snapshotComplete(1, live, liveReq.requestID)
	l := f.m.session(sid(1)).lane(pre)
	expect(t, l.lateSet && l.repeat.set && l.repeat.at.Equal(rewind), true, "setup: the late lane repeats the rewind's start")

	// the queue stays stale for 40 minutes, with the producers' alives on time
	resets := 0
	for episode := 0; episode < 8; episode++ {
		f.runFor(2 * time.Minute)
		before = f.calls()
		f.stale(1, 3*time.Minute, 4*time.Minute, f.untilAsked(before))
		if f.calls() > before {
			for _, c := range f.snapshots(pre)[len(f.snapshots(pre))-1:] {
				f.accept(c)
			}
			f.accept(f.lastSnapshot(live))
			t.Logf("episode %d: now %s low %s asked from %s, resets so far %d", episode, fmtTime(f.now()), fmtTime(lowOf(f.feed, pre)), fmtTime(f.lastSnapshot(pre).after), len(f.out.resets))
			if len(f.out.resets) > resets {
				resets = len(f.out.resets)
				f.resetDone()
			}
		}
	}
	for _, line := range f.logs.take() {
		if strings.Contains(line, "safety net") || strings.Contains(line, "reset") {
			t.Log(line)
		}
	}
	t.Logf("resets made over the episodes: %d; lagging=%v; lateAsked=%v", len(f.out.resets), f.lagging(1), l.lateAsked)
	if len(f.out.resets) == 0 {
		t.Errorf("a queue stale for 40 minutes is never reset: the lane owes %s, out of the window, and every net recovery is judged at the window's start", fmtTime(rewind))
	}
}

// The recovery the net asks for is clamped to the window's edge and completes: the owed start
// does not remain and nothing is asked again in a loop; the late lane, once on time, clears.
func TestBreakerWindowLate_OwedStartOutOfTheWindowIsAskedOnceAndClearsWhenTheLaneIsOnTime(t *testing.T) {
	f, x, req := lanePastARecoveryStart(t)
	taken := f.stamp()
	at := f.now().Add(-25 * time.Second)
	f.advance(time.Second)
	f.complete(req, 1, 2)
	f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
	l := laneOf(f, 1, pre)
	expect(t, l.repeat.set && l.repeat.at.Equal(x), true, "setup: the late start repeats x")
	// x leaves the window: a producer whose window is one minute is not this feed's, so the
	// start is moved back instead
	before := len(f.snapshots(pre))
	l.repeat = repeatStart{at: f.now().Add(-61 * time.Minute), set: true}
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	f.runWithAlives(30 * time.Second)
	calls := len(f.snapshots(pre))
	if calls == before {
		t.Fatalf("no recovery was asked for the owed start")
	}
	next := f.lastSnapshot(pre)
	if next.requestID == req.requestID {
		t.Fatalf("the last request is still the completed one %d", req.requestID)
	}
	low := lowOf(f, pre)
	if next.after.IsZero() || next.after.Before(low) || next.after.After(low.Add(edgeMargin(f.m.byID[pre]))) {
		t.Fatalf("asked from %s, want within [%s, %s]", fmtTime(next.after), fmtTime(low), fmtTime(low.Add(edgeMargin(f.m.byID[pre]))))
	}
	f.complete(next, 1, 2)
	f.runWithAlives(2 * time.Minute)
	expect(t, len(f.snapshots(pre)), calls, "nothing is asked again once it completed")
	expect(t, f.isDown(pre), false, "the producer is up")
	expect(t, l.lateSet, false, "the lane is on time again")
	expect(t, len(l.lateAsked), 0, "no owed start is left")
	expect(t, l.repeat.set, false, "no start to repeat is left")
	point, _ := f.resume(pre)
	if point.Before(lowOf(f, pre)) {
		t.Errorf("the point %s is before the window's start %s: the owed start did not clear", fmtTime(point), fmtTime(lowOf(f, pre)))
	}
}

// Asked again and refused or never completed: the re-issues are never before the window's start
// as the window moves on (the API refuses that), and the requests are paced: none before each
// backoff deadline, exactly one at it, and the slow retry interval after the re-issues are spent.
func TestBreakerWindowLate_ReissuesOfAnOldAskedStartStayInsideTheWindowAndArePaced(t *testing.T) {
	f := windowFeed(t, 4, 1)
	tr := f.m.byID[live]
	now := f.now()
	tr.gap = &gap{from: now.Add(-time.Minute), asked: starts(nil).with(now.Add(-10 * time.Minute))}
	f.m.gapSeq++
	tr.gap.seq = f.m.gapSeq
	f.alive(live)
	req := f.lastSnapshot(live)
	if req.after.IsZero() {
		t.Fatalf("a timed start was owed but a full snapshot was asked")
	}
	pauses := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, slowRetryInterval, slowRetryInterval}
	for i, pause := range pauses {
		if low := lowOf(f, live); req.after.Before(low) {
			t.Fatalf("round %d: asked from %s, before the window's start %s", i, fmtTime(req.after), fmtTime(low))
		}
		if f.inFlight(live) != req.requestID {
			t.Fatalf("round %d: the request is not in flight", i)
		}
		n := len(f.snapshots(live))
		f.refuse(req)
		elapsed := time.Duration(0)
		for elapsed < pause {
			step := min(time.Second, pause-elapsed)
			f.advance(step)
			elapsed += step
			if elapsed < pause {
				if len(f.snapshots(live)) != n {
					t.Fatalf("round %d: a request went out %s after the failure, before the backoff %s", i, elapsed, pause)
				}
				if (elapsed/time.Second)%5 == 0 {
					f.alive(live)
				}
			}
		}
		if got := len(f.snapshots(live)); got != n+1 {
			t.Fatalf("round %d: %d requests at the backoff %s, want exactly one", i, got-n, pause)
		}
		req = f.lastSnapshot(live)
		if f.inFlight(live) != req.requestID {
			t.Fatalf("round %d: the request at the backoff is not in flight", i)
		}
		if req.after.IsZero() {
			t.Fatalf("round %d: a timed start was owed but a full snapshot was asked", i)
		}
	}
	if low := lowOf(f, live); req.after.Before(low) {
		t.Fatalf("asked from %s, before the window's start %s", fmtTime(req.after), fmtTime(low))
	}
}

// ---- the close, and the owed start clearing

// A late delivery taken before a completion, still queued in the actor as the feed closes
// (sampleAtClose), and judged there: the point published at the close is no later than the
// start the completion asked from, whether the sample is a message or a held alive.
func TestBreakerWindowLate_SampleHeldAtCloseKeepsTheStartOfACompletionAfterItsTake(t *testing.T) {
	for _, kind := range []string{"processed", "held alive"} {
		t.Run(kind, func(t *testing.T) {
			f, x, req := lanePastARecoveryStart(t)
			taken := f.stamp()
			at := f.now().Add(-25 * time.Second)
			f.advance(time.Second)
			f.complete(req, 1, 2)
			f.alive(pre)
			var facts []fact
			if kind == "processed" {
				facts = []fact{factProcessed{session: sid(1), producer: pre, generatedAt: at, taken: taken, gen: f.gen(1)}}
			} else {
				facts = []fact{factSessionAlive{session: sid(1), producer: pre, generatedAt: at, taken: taken, gen: f.gen(1), subscribed: true, held: true}}
			}
			f.m.beginClosing()
			closeWithSamplesQueued(f.m, facts, nil)
			low := time.Time{}
			set := false
			for _, p := range f.out.pointsOf(pre) {
				if !set || p.Before(low) {
					low, set = p, true
				}
			}
			last, _ := f.out.lastPoint(pre)
			if !set || low.After(x) {
				t.Errorf("the lowest point at the close is %s (set %v), later than the start %s the completion after the take asked from (lateAsked %v)",
					fmtTime(low), set, fmtTime(x), laneOf(f, 1, pre).lateAsked)
			}
			if last.After(x) {
				t.Errorf("the point at the close is %s, later than the start %s the completion after the take asked from (lateAsked %v)",
					fmtTime(last), fmtTime(x), laneOf(f, 1, pre).lateAsked)
			}
		})
	}
}

// A full snapshot completion handled after a late take is not kept as the zero: once the lane is
// on time again it is asked for once, from a timed start, completes, and nothing is owed: no
// loop, the producer is up, and the point is a timed one again.
func TestBreakerWindowLate_CompletedFullSnapshotIsNotAskedAgainAfterALateTake(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	f.runWithAlives(30 * time.Second)
	at := f.now().Add(-25 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	f.advance(time.Second)
	f.complete(first, 1)
	f.complete(f.lastSnapshot(live), 1)
	f.advance(time.Second)
	f.live(1, pre, 0)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && !l.lateAsked.fullSnapshot(), true, "setup: no zero is kept")
	n := len(f.snapshots(pre))
	for i := 0; i < 12 && len(f.snapshots(pre)) == n; i++ {
		f.runWithAlives(10 * time.Second)
		for _, s := range f.opened {
			f.live(s, pre, 0)
		}
	}
	if len(f.snapshots(pre)) == n {
		t.Fatalf("the late start is never asked for once the lane is on time")
	}
	again := f.lastSnapshot(pre)
	expect(t, again.after.IsZero(), false, "asked as a timed start")
	f.complete(again, 1)
	n = len(f.snapshots(pre))
	for i := 0; i < 20; i++ {
		f.runWithAlives(10 * time.Second)
		f.live(1, pre, 0)
	}
	expect(t, len(f.snapshots(pre)), n, "nothing more is asked")
	expect(t, f.isDown(pre), false, "the producer is up")
	point, _ := f.resume(pre)
	expect(t, point.IsZero(), false, "the point is a timed one again")
}

// A window of four minutes, a late lane owing a start ten minutes back: once on time it asks
// from inside the window (never before it), completes, and the owed start clears.
func TestBreakerWindowLate_ShortWindowLateLaneOwingAnOldStartAsksInsideTheWindowOnce(t *testing.T) {
	f := windowFeed(t, 4, 1)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "setup: late")
	l.lateAsked = starts(nil).with(f.now().Add(-10 * time.Minute))
	l.genuine = true
	n := len(f.snapshots(pre))
	for i := 0; i < 12 && len(f.snapshots(pre)) == n; i++ {
		f.runWithAlives(10 * time.Second)
		f.live(1, pre, 0)
	}
	if len(f.snapshots(pre)) == n {
		t.Fatalf("the owed start is never asked for")
	}
	req := f.lastSnapshot(pre)
	low := lowOf(f, pre)
	if req.after.IsZero() || req.after.Before(low) || req.after.After(low.Add(edgeMargin(f.m.byID[pre]))) {
		t.Fatalf("asked from %s, want within [%s, %s]", fmtTime(req.after), fmtTime(low), fmtTime(low.Add(edgeMargin(f.m.byID[pre]))))
	}
	f.complete(req, 1)
	n = len(f.snapshots(pre))
	f.runWithAlives(time.Minute)
	f.live(1, pre, 0)
	f.runWithAlives(time.Minute)
	expect(t, len(f.snapshots(pre)), n, "nothing more is asked")
	expect(t, f.isDown(pre), false, "up")
	expect(t, l.lateSet, false, "no late start left")
	expect(t, len(l.lateAsked), 0, "no owed start left")
}
