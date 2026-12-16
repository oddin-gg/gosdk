package recovery

import (
	"fmt"
	"math/rand"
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
func TestBreakerWindowLate_RefusedReissueKeepsInsideStartsAndStaysInTheWindow(t *testing.T) {
	for _, refused := range []bool{false, true} {
		for _, askedAt := range []time.Duration{-61 * time.Minute, -30 * time.Minute} {
			t.Run(fmt.Sprintf("refused=%v asked=%v", refused, askedAt), func(t *testing.T) {
				f := windowFeed(t, 60, 1)
				tr := f.m.byID[live]
				now := f.now()
				from := now.Add(-5 * time.Minute)
				asked := now.Add(askedAt)
				tr.gap = &gap{from: from, asked: starts(nil).with(asked)}
				tr.refused = refused
				low := lowOf(f, live)
				after, _ := f.m.after(tr, f.m.oldestGap(tr))
				if after.Before(low) {
					t.Fatalf("asked from %s, before the window's start %s", fmtTime(after), fmtTime(low))
				}
				if after.After(from) {
					t.Fatalf("asked from %s, later than the gap's own start %s", fmtTime(after), fmtTime(from))
				}
				if !asked.Before(low) && after.After(asked) {
					t.Fatalf("asked from %s, later than the inside start %s", fmtTime(after), fmtTime(asked))
				}
			})
		}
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
	expect(t, containsTime(l.lateAsked, x), true, "the late start keeps the recovery's start")
	end, _ := f.resume(pre)
	expect(t, end.After(x), false, "the point after the settle is no later than the start owed")
	if mid.After(x) {
		t.Errorf("between the completion and the settle the point is %s, later than the start %s the held alive will owe", fmtTime(mid), fmtTime(x))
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
			})
		}
	}
}

// A full snapshot completion handled after the take is kept (the queue may have lost its
// replay), one handled before it is not: no zero in the late start, no zero point.
func TestBreakerWindowLate_FullSnapshotCompletionAfterTheTakeIsKeptBeforeItIsNot(t *testing.T) {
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
			expect(t, l.lateAsked.fullSnapshot(), after, "the zero is kept only for a completion after the take")
			point, _ := f.resume(pre)
			expect(t, point.IsZero(), after, "the published point is the zero time only then")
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
			f.complete(req, 1, 2)
			f.runWithAlives(5 * time.Second)
			if laneTwoFirst {
				f.live(2, pre, 0)
				f.runWithAlives(5 * time.Second)
				f.live(1, pre, 0)
			} else {
				f.live(1, pre, 0)
				f.runWithAlives(5 * time.Second)
				f.live(2, pre, 0)
			}
			f.runWithAlives(5 * time.Second)
			y := laneOf(f, 2, pre).checkpoint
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
			f.advance(time.Second)
			f.live(1, pre, 0)
			l := laneOf(f, 1, pre)
			expect(t, l.lateSet, true, "the delivery is late")
			expect(t, containsTime(l.lateAsked, x), false, "the first completion was handled before the take")
			if !containsTime(l.lateAsked, y) {
				t.Errorf("the second completion's start %s is not kept: %v (lateFrom %s)", fmtTime(y), l.lateAsked, fmtTime(l.lateFrom))
			}
			point, _ := f.resume(pre)
			if point.After(y) {
				t.Errorf("the point %s is later than the start %s owed", fmtTime(point), fmtTime(y))
			}
		})
	}
}

// ---- the safety net and a start that stays owed

// A lane that owes a start that has left the window (the rewind's, kept in lateAsked while the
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
	expect(t, l.lateSet && containsTime(l.lateAsked, rewind), true, "setup: the late lane owes the rewind's start")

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
	expect(t, containsTime(l.lateAsked, x), true, "setup: the late start owes x")
	// x leaves the window: a producer whose window is one minute is not this feed's, so the
	// start is moved back instead
	l.lateAsked = starts{f.now().Add(-61 * time.Minute)}
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	f.runWithAlives(30 * time.Second)
	calls := len(f.snapshots(pre))
	next := f.lastSnapshot(pre)
	low := lowOf(f, pre)
	if !next.after.IsZero() && next.after.Before(low) {
		t.Fatalf("asked from %s, before the window's start %s", fmtTime(next.after), fmtTime(low))
	}
	f.complete(next, 1, 2)
	f.runWithAlives(2 * time.Minute)
	expect(t, len(f.snapshots(pre)), calls, "nothing is asked again once it completed")
	expect(t, f.isDown(pre), false, "the producer is up")
	expect(t, l.lateSet, false, "the lane is on time again")
	point, _ := f.resume(pre)
	if point.Before(lowOf(f, pre).Add(-time.Hour)) {
		t.Errorf("a point of %s is still published, an hour before the window's start: the owed start did not clear", fmtTime(point))
	}
}

// Asked again and refused or never completed: the re-issues are never before the window's start
// as the window moves on (the API refuses that), and the requests are paced.
func TestBreakerWindowLate_ReissuesOfAnOldAskedStartStayInsideTheWindowAndArePaced(t *testing.T) {
	f := windowFeed(t, 4, 1)
	tr := f.m.byID[live]
	now := f.now()
	tr.gap = &gap{from: now.Add(-time.Minute), asked: starts(nil).with(now.Add(-10 * time.Minute))}
	f.m.gapSeq++
	tr.gap.seq = f.m.gapSeq
	f.alive(live)
	f.advance(10 * time.Millisecond)
	start := len(f.snapshots(live))
	for i := 0; i < 40; i++ {
		calls := f.snapshots(live)
		last := calls[len(calls)-1]
		if f.inFlight(live) == last.requestID {
			if last.after.IsZero() {
				t.Fatalf("a timed start was owed but a full snapshot was asked")
			}
			if low := lowOf(f, live); last.after.Before(low) {
				t.Fatalf("round %d: asked from %s, before the window's start %s", i, fmtTime(last.after), fmtTime(low))
			}
			f.refuse(last)
		}
		f.runWithAlives(20 * time.Second)
	}
	total := len(f.snapshots(live)) - start
	t.Logf("requests over 40 refused rounds of 20s: %d", total)
	if total > 60 {
		t.Errorf("%d requests in 800 seconds: not paced", total)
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
			if last.After(x) {
				t.Errorf("the point at the close is %s, later than the start %s the completion after the take asked from (lateAsked %v)",
					fmtTime(last), fmtTime(x), laneOf(f, 1, pre).lateAsked)
			}
		})
	}
}

// A full snapshot completion handled after a late take is kept (zero in the late start). Once
// the lane is on time again it is asked for once, completes, and nothing is owed: no loop, the
// producer is up, and the point is a timed one again.
func TestBreakerWindowLate_KeptFullSnapshotIsAskedOnceAndClears(t *testing.T) {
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
	expect(t, l.lateSet && l.lateAsked.fullSnapshot(), true, "setup: the zero is kept")
	n := len(f.snapshots(pre))
	for i := 0; i < 12 && len(f.snapshots(pre)) == n; i++ {
		f.runWithAlives(10 * time.Second)
		for _, s := range f.opened {
			f.live(s, pre, 0)
		}
	}
	if len(f.snapshots(pre)) == n {
		t.Fatalf("the kept full snapshot is never asked for once the lane is on time")
	}
	again := f.lastSnapshot(pre)
	expect(t, again.after.IsZero(), true, "asked as a full snapshot")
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

// An alive delayed in transit makes the window's start read early; after a refusal the re-issue
// reads the latest clock of the minute: the request is then no earlier than the API's window by
// the on-time alives' reading.
func TestBreakerWindowLate_RefusedReissueWithADelayedAliveAsksFromInsideTheAPIsWindow(t *testing.T) {
	f := windowFeed(t, 60, 1)
	tr := f.m.byID[live]
	now := f.now()
	f.m.alive(live, now.Add(-30*time.Second), now.Add(-30*time.Second), f.stamp(), true) // delayed by 30s
	tr.gap = &gap{from: now.Add(-5 * time.Minute), asked: starts(nil).with(now.Add(-61 * time.Minute))}
	tr.refused = true
	apiLow := tr.latestNow(f.stamp()).Add(-time.Hour)
	after, _ := f.m.after(tr, f.m.oldestGap(tr))
	if after.Before(apiLow) {
		t.Fatalf("the re-issue asks from %s, before the window's start %s as the on-time alives place it", fmtTime(after), fmtTime(apiLow))
	}
}
