package recovery

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// i1: an unfinished full snapshot is abandoned before session 2 saw its marker, so session 2's
// zero lives only in the recovery's record of what it did not deliver. A timed recovery after it
// reaches session 2: its marker does not stand for the full snapshot, so the held late alive that
// is judged afterwards still finds the zero.
func TestReachedBy_TimedRecoveryDoesNotClearTheUndeliveredFullSnapshot(t *testing.T) {
	f, at, taken := secondFullAbandoned(t, false)
	f.m.sessionAlive(sid(2), f.gen(2), live, at, at, taken, true, true)
	ln := laneOf(f, 2, live)
	if len(ln.held) != 1 {
		t.Fatalf("setup: the late alive is not held: %+v", ln)
	}
	f.advance(time.Second)
	f.unsubscribed(live)
	f.advance(time.Second)
	f.unsubscribed(live)
	f.alive(live)
	timed := f.m.byID[live].active
	if timed == nil || timed.after.IsZero() || !timed.awaited[sid(2)] {
		t.Fatalf("setup: no timed recovery awaited by session 2: %+v", timed)
	}
	f.accept(f.lastSnapshot(live))
	f.snapshotCompleteReceived(2, live, timed.requestID)
	if !f.m.byID[live].ended[len(f.m.byID[live].ended)-1].undelivered[sid(2)] {
		t.Fatal("the timed recovery's marker cleared the full snapshot's record for session 2")
	}
	// what judges the held alive (judge, by way of lateFound) reads the starts of the recoveries
	// whose messages the lane's queue may hold: the full snapshot's zero is among them
	if asked := f.m.heldAsked(f.m.byID[live], f.m.session(sid(2)), ln, ln.start()); !asked.fullSnapshot() {
		t.Fatalf("the starts the held alive is judged with are %v, want the zero of the full snapshot that was given up", asked)
	}
}

// The rule of reachedBy: a recovery that asked from a start stands for the earlier ended ones
// that asked from the same start or a later one, never for one that asked from an earlier start.
func TestReachedBy_OnlyARecoveryThatAskedNoLaterStandsForTheEarlierOnes(t *testing.T) {
	early, late := time.UnixMilli(1000), time.UnixMilli(2000)
	cases := []struct {
		name        string
		earlier     time.Time
		later       time.Time
		wantCleared bool
	}{
		{"full over timed", early, time.Time{}, true},
		{"full over full", time.Time{}, time.Time{}, true},
		{"timed over full", time.Time{}, early, false},
		{"timed over a timed start no earlier", early, early, true},
		{"timed from earlier over timed", late, early, true},
		{"timed from later over timed", early, late, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), 60)
			f.open(1, all)
			f.startFeed()
			tr := f.m.byID[live]
			id := sid(1)
			tr.ended = []ended{
				{requestID: 1, seq: 1, retry: retryRange{after: c.earlier}, undelivered: map[uuid.UUID]bool{id: true}},
			}
			f.m.reachedBy(tr, &active{seq: 2, after: c.later}, id)
			if got := !tr.ended[0].undelivered[id]; got != c.wantCleared {
				t.Fatalf("cleared %v, want %v", got, c.wantCleared)
			}
		})
	}
}

// A clamped recovery (after later than netAfter) clears from both stores only the timed starts
// before netAfter: a start at netAfter or between it and after stands, and so does an
// undelivered full snapshot's zero.
func TestReachedBy_ClampedRecoveryClearsOnlyStartsBeforeTheWindowEdge(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.aliveOffBy(pre, 90*time.Minute, true)
	f.complete(f.lastSnapshot(pre), 1)
	for range 3 {
		f.clock.advance(10 * time.Second)
		f.aliveOffBy(pre, 90*time.Minute, true)
		gen := f.now().Add(90 * time.Minute)
		f.m.processed(sid(1), f.gen(1), pre, gen, f.m.markOf(pre, gen, f.stamp()), f.stamp(), 0)
	}
	f.lost(1)
	f.reopened(1)
	f.aliveOffBy(pre, 90*time.Minute, true)
	tr := f.m.byID[pre]
	a := tr.active
	if a == nil || a.netAfter.IsZero() || !a.after.After(a.netAfter) {
		t.Fatalf("setup: no clamped recovery in flight: %+v", a)
	}
	expired := a.netAfter.Add(-time.Second)
	atEdge := a.netAfter
	between := a.netAfter.Add(a.after.Sub(a.netAfter) / 2)
	full := time.Time{}
	id := sid(1)
	mk := func(requestID int, at time.Time) ended {
		return ended{requestID: requestID, seq: 1, retry: retryRange{after: at}, undelivered: map[uuid.UUID]bool{id: true}}
	}
	tr.ended = []ended{
		mk(1, expired),
		mk(2, atEdge),
		mk(3, between),
		mk(4, full),
	}
	ln := laneOf(f, 1, pre)
	ln.owed = starts(nil).with(expired).with(atEdge).with(between).with(full)
	f.m.reachedBy(tr, a, id)
	cases := []struct {
		name     string
		at       time.Time
		wantKept bool
		endedIdx int
	}{
		{"expired", expired, false, 0},
		{"at netAfter", atEdge, true, 1},
		{"between netAfter and after", between, true, 2},
		{"full snapshot", full, true, 3},
	}
	for _, c := range cases {
		if got := tr.ended[c.endedIdx].undelivered[id]; got != c.wantKept {
			t.Errorf("%s: ended.undelivered kept = %v, want %v", c.name, got, c.wantKept)
		}
		if got := containsTime(ln.owed, c.at); got != c.wantKept {
			t.Errorf("%s: lane.owed kept = %v, want %v (owed %v)", c.name, got, c.wantKept, ln.owed)
		}
	}
}

// A clamped recovery whose earliest inside start equals the window's start asks from that
// start (after == netAfter): its effective start still lay before the window, so reachedBy
// retires the expired timed starts from both stores.
func TestReachedBy_ClampToAnInsideStartAtTheWindowStartRetiresExpiredStarts(t *testing.T) {
	f := windowFeed(t, 60, 1)
	tr := f.m.byID[live]
	low := lowOf(f, live)
	expired := low.Add(-time.Minute)
	tr.gap = &gap{from: low, asked: starts(nil).with(expired)}
	f.m.gapSeq++
	tr.gap.seq = f.m.gapSeq
	f.m.maybeRequest(tr, f.m.mono())
	a := tr.active
	if a == nil || !a.after.Equal(a.netAfter) || !a.after.Equal(low) || !a.beforeWindow {
		t.Fatalf("setup: no clamped recovery at the window's start: %+v", a)
	}
	id := sid(1)
	tr.ended = []ended{{requestID: 1, seq: 1, retry: retryRange{after: expired}, undelivered: map[uuid.UUID]bool{id: true}}}
	ln := laneOf(f, 1, live)
	ln.owed = starts(nil).with(expired)
	f.m.reachedBy(tr, a, id)
	if tr.ended[0].undelivered[id] {
		t.Errorf("the expired start is still undelivered after a recovery clamped to the window's start")
	}
	if containsTime(ln.owed, expired) {
		t.Errorf("the expired start is still owed after a recovery clamped to the window's start: %v", ln.owed)
	}
}

// A recovery clamped exactly to the window's start (an expired asked start forces the clamp,
// earliestInWindow == low, so after == netAfter) completes for a lane whose previous checkpoint
// predates low: its completion's jump is clamped, so the lane's first delivery after it, late,
// keeps the old checkpoint and the start asked (low), and the published point does not skip
// past the replay.
func TestBreakerWindowLate_CompletionClampedExactlyToTheWindowStartKeepsItsStartForALateDelivery(t *testing.T) {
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
	f.complete(req, 1)
	if len(l.jumps) != 1 || !l.jumps[0].clamped || !l.jumps[0].from.Equal(old) || !l.jumps[0].repeat.set || !l.jumps[0].repeat.at.Equal(low) {
		t.Fatalf("the completion's jump is %+v, want a clamped one from %s repeating %s", l.jumps, fmtTime(old), fmtTime(low))
	}
	jumped := l.jumpedBy(f.stamp().mono)
	if !jumped.set || !jumped.from.Equal(old) || !jumped.repeat.set || !jumped.repeat.at.Equal(low) {
		t.Fatalf("jumpedBy returned %+v, want from %s and repeat %s", jumped, fmtTime(old), fmtTime(low))
	}
	f.advance(time.Second)
	f.live(1, live, 25*time.Second)
	if !l.lateSet {
		t.Fatalf("setup: the first delivery after the completion is not late")
	}
	if l.lateFrom.After(low) {
		t.Errorf("the late start is %s, past the completion's start %s", fmtTime(l.lateFrom), fmtTime(low))
	}
	if !l.repeat.set || !l.repeat.at.Equal(low) {
		t.Errorf("the late start's repeat %+v misses the completion's start %s", l.repeat, fmtTime(low))
	}
	point, ok := f.resume(live)
	if !ok {
		t.Fatalf("no point is published")
	}
	if point.After(low) {
		t.Errorf("the published point %s is past the completion's start %s", fmtTime(point), fmtTime(low))
	}
}

// Control: an unclamped recovery with a real netAfter equal to after keeps an earlier timed
// start in ended.undelivered and lane.owed: only a recovery clamped to the window retires
// starts before netAfter.
func TestReachedBy_UnclampedRecoveryKeepsEarlierTimedStarts(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	tr := f.m.byID[live]
	id := sid(1)
	after := time.UnixMilli(2000)
	earlier := after.Add(-time.Minute)
	tr.ended = []ended{{requestID: 1, seq: 1, retry: retryRange{after: earlier}, undelivered: map[uuid.UUID]bool{id: true}}}
	ln := laneOf(f, 1, live)
	ln.owed = starts(nil).with(earlier)
	f.m.reachedBy(tr, &active{seq: 2, after: after, netAfter: after}, id)
	if !tr.ended[0].undelivered[id] {
		t.Errorf("an unclamped recovery cleared the earlier timed start from ended.undelivered")
	}
	if !containsTime(ln.owed, earlier) {
		t.Errorf("an unclamped recovery cleared the earlier timed start from lane.owed: %v", ln.owed)
	}
}

// timedRecoveryWaitingOnlyForSession1 is two sessions, session 2 having missed a full snapshot of
// the prematch producer; a timed recovery of the live producer is in flight, settled for session
// 2 and waiting only for session 1.
func timedRecoveryWaitingOnlyForSession1(t *testing.T, moreGaps bool) *feed {
	t.Helper()
	f, ln := missedFullQuiet(t)
	f.advance(time.Second)
	f.unsubscribed(live)
	f.advance(time.Second)
	if moreGaps {
		// a second unsubscribed alive: a gap the recovery does not cover is left after it
		f.unsubscribed(live)
	}
	f.alive(live)
	a := f.m.byID[live].active
	if a == nil || a.after.IsZero() || !a.awaited[sid(1)] || !a.awaited[sid(2)] {
		t.Fatalf("setup: no timed recovery of the live producer awaited by both sessions: %+v", a)
	}
	f.complete(f.lastSnapshot(live), 2)
	if a := f.m.byID[live].active; a == nil || !a.seen[sid(2)] || !a.settled[sid(2)] || a.seen[sid(1)] || !a.awaited[sid(1)] {
		t.Fatalf("setup: the recovery does not wait only for session 1: %+v", a)
	}
	if !ln.missedFull {
		t.Fatal("setup: session 2 did not miss the full snapshot")
	}
	f.m.settings.staleLimit = 12 * time.Second
	f.m.settings.staleWindow = time.Second
	return f
}

// i5: the closure of the only session a recovery waits for is queued with samples of another
// producer that make the net reach a reset: the running machine completes the recovery on the
// closure and the net's reset asks a full snapshot for the lane that missed one; the close does
// the same bookkeeping, so it owes the full snapshot too, and tells the outside nothing of the
// completion (no status, no end, no request).
func TestSettledClose_QueuedClosureOfTheOnlySessionAwaitedCompletesTheRecoveryAsTheRunningMachineDoes(t *testing.T) {
	sequence := func(f *feed) []fact {
		deliver := func(age time.Duration) fact {
			return factProcessed{gen: f.gen(2), session: sid(2), producer: pre, generatedAt: f.now().Add(-age), taken: f.stamp()}
		}
		first := deliver(15 * time.Second)
		f.clock.advance(2 * time.Second)
		second := deliver(15 * time.Second)
		f.clock.advance(time.Second)
		return []fact{first, second, deliver(0)}
	}
	control := timedRecoveryWaitingOnlyForSession1(t, false)
	completed := control.m.counters.completed
	control.close(1)
	if control.m.counters.completed != completed+1 {
		t.Fatalf("setup: the running machine did not complete the recovery on the closure: %+v", control.m.counters)
	}
	for _, d := range sequence(control) {
		runningHandles(control, d)
	}
	if control.m.session(sid(2)).pending == nil {
		t.Fatal("setup: the running net did not start a reset")
	}
	if a := control.m.byID[pre].active; a == nil || !a.after.IsZero() {
		t.Fatalf("setup: the running machine asks %+v, want a full snapshot", a)
	}

	f := timedRecoveryWaitingOnlyForSession1(t, false)
	told, finished, asked := len(f.out.statuses), len(f.out.finishes), len(f.out.calls)
	completed = f.m.counters.completed
	f.m.beginClosing()
	f.close(1)
	if f.m.counters.completed != completed+1 {
		t.Fatalf("the recovery that waited only for the closed session did not complete at the close: %+v", f.m.counters)
	}
	if len(f.out.statuses) != told || len(f.out.finishes) != finished || len(f.out.calls) != asked {
		t.Fatalf("the close told the outside of the completion: statuses %d->%d, ends %d->%d, requests %d->%d",
			told, len(f.out.statuses), finished, len(f.out.finishes), asked, len(f.out.calls))
	}
	for _, d := range sequence(f) {
		f.m.sampleAtClose(d)
	}
	if !f.m.session(sid(2)).wouldReset {
		t.Fatal("the close did not note the reset the net would have made")
	}
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point published")
	}
	wantZeroAndFullRestart(t, point)
}

// i2: the net's reset is awaiting the API's acceptance when the close comes, a fresh sample
// handled at the close clears the lane's stale mark, and the acceptance is queued. The running
// machine makes the reset on the acceptance, and the gap it opens for the disabled producer's lane
// asks the full snapshot that lane holds through a jump; the close remembers what the pending
// reset's gaps would ask, so the published point of that producer is the zero time.
func TestSettledClose_ResetAwaitingAcceptanceAtTheCloseKeepsWhatItsGapsWouldAsk(t *testing.T) {
	setup := func() (*feed, []fact) {
		f := laneHoldingAFullSnapshotThroughAJump(t)
		f.cat.setDisabled(live, true)
		deliver := func(age time.Duration) fact {
			return factProcessed{gen: f.gen(2), session: sid(2), producer: pre, generatedAt: f.now().Add(-age), taken: f.stamp()}
		}
		first := deliver(15 * time.Second)
		f.clock.advance(2 * time.Second)
		second := deliver(15 * time.Second)
		f.clock.advance(time.Second)
		return f, []fact{first, second, deliver(0)}
	}
	control, facts := setup()
	for _, d := range facts[:2] {
		runningHandles(control, d)
	}
	if control.m.session(sid(2)).pending == nil {
		t.Fatal("setup: the running net did not start a reset")
	}
	runningHandles(control, facts[2])
	control.accept(control.lastSnapshot(pre))
	if control.m.session(sid(2)).underway == 0 {
		t.Fatal("setup: the acceptance did not make the reset")
	}
	if g := laneOf(control, 2, live).gap; g == nil || !g.asked.fullSnapshot() {
		t.Fatalf("setup: the reset's gap of the disabled producer asks %+v, want the zero", g)
	}

	f, facts := setup()
	for _, d := range facts[:2] {
		runningHandles(f, d)
	}
	if f.m.session(sid(2)).pending == nil {
		t.Fatal("setup: the net did not start a reset")
	}
	runningHandles(f, facts[2])
	if laneOf(f, 2, pre).above {
		t.Fatal("setup: the fresh sample did not clear the lane's stale mark")
	}
	f.m.beginClosing()
	if !f.m.session(sid(2)).wouldReset {
		t.Fatal("the close did not keep the reset that was awaiting the acceptance")
	}
	f.m.quietLanesAtClose()
	f.m.settleAtClose()
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(live)
	if !ok {
		t.Fatal("no point published")
	}
	wantZeroAndFullRestart(t, point)
}

// The completion a queued closure causes goes on as the running machine's does: the gap left
// asks the next recovery, which is in flight in the state and is not sent.
func TestSessionClosed_CompletionAtTheCloseAsksTheNextRecoveryInTheStateAndSendsNothing(t *testing.T) {
	setup := func() *feed {
		return timedRecoveryWaitingOnlyForSession1(t, true)
	}
	control := setup()
	requested := control.m.counters.requested
	control.close(1)
	if control.m.counters.requested != requested+1 || len(control.snapshots(live)) == 0 {
		t.Fatalf("setup: the running machine asked no next recovery: %+v", control.m.counters)
	}
	f := setup()
	requested, sent := f.m.counters.requested, len(f.out.calls)
	f.m.beginClosing()
	f.close(1)
	if f.m.counters.requested != requested+1 {
		t.Fatalf("the close left the next recovery out of the state: %+v", f.m.counters)
	}
	if len(f.out.calls) != sent {
		t.Fatalf("the close sent %d requests", len(f.out.calls)-sent)
	}
	// only what the closure caused is quiet: what comes after it is told as it is
	told := len(f.out.statuses)
	f.connectionDown()
	if len(f.out.statuses) == told {
		t.Fatal("the outbox stayed quiet after the closure was handled")
	}
}
