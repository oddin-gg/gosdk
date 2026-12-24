package recovery

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// refuseRecoveries makes n recoveries of the producer that the API refuses, one after the other,
// each for a gap a producer's own unsubscribed alive opens.
func refuseRecoveries(t *testing.T, f *feed, p, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		f.advance(time.Minute)
		// the surviving session keeps taking what the producer sends: its lane is on time
		f.sessionAlive(2, p)
		f.unsubscribed(p)
		f.advance(time.Second)
		f.alive(p)
		if f.inFlight(p) == 0 {
			t.Fatalf("setup: refusal %d: no recovery in flight", i)
		}
		f.refuse(f.lastSnapshot(p))
		if f.inFlight(p) != 0 {
			t.Fatalf("setup: refusal %d: the recovery is still in flight", i)
		}
	}
}

// i3: an abandoned full snapshot never reached session 2's lane, and the record of it
// (ended.undelivered) is the lane's only one. Eight later recoveries of the producer end, the
// record goes, and a loss of session 2's queue still asks the full snapshot: what the lane owes
// moved into the lane (missedFull) as the record went.
func TestRemember_EvictedFullSnapshotStaysOwedByTheLaneThatNeverReceivedIt(t *testing.T) {
	f, _, _ := secondFullAbandoned(t, false)
	tr := f.m.byID[live]
	if len(tr.ended) == 0 || !tr.ended[len(tr.ended)-1].undelivered[sid(2)] || !tr.ended[len(tr.ended)-1].retry.after.IsZero() {
		t.Fatalf("setup: no undelivered full snapshot record for session 2: %+v", tr.ended)
	}
	refuseRecoveries(t, f, live, endedRemembered)
	for _, e := range tr.ended {
		if e.retry.after.IsZero() {
			t.Fatalf("setup: the full snapshot's record is still remembered: %+v", tr.ended)
		}
	}
	f.lost(2)
	if ln := laneOf(f, 2, live); ln.gap == nil || !f.m.asksFullSnapshot(tr) {
		t.Fatalf("after the loss the producer asks %v with the lane's gap %+v, want the full snapshot the lane never received", f.m.asksFullSnapshot(tr), ln.gap)
	}
}

// refusedGapOfSession1 is two recovered sessions; session 1 loses its queue, which opens the
// gap of the live producer, and the API refuses the recovery of it: the producer is down with the
// net's backoff running, and session 1 owns the only gap.
func refusedGapOfSession1(t *testing.T) *feed {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.advance(5 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	if f.inFlight(live) == 0 {
		t.Fatal("setup: no recovery in flight")
	}
	f.refuse(f.lastSnapshot(live))
	tr := f.m.byID[live]
	if !tr.down || tr.retryAt == 0 || !tr.refused {
		t.Fatalf("setup: the producer is not down with a backoff: down %v retryAt %v refused %v", tr.down, tr.retryAt, tr.refused)
	}
	f.advance(time.Second)
	f.alive(live)
	return f
}

// i4: the closure of the session that owns the only gap of a producer rearms the producer and
// clears the backoff at the close as it does when the feed runs, and tells the outside nothing
// of it; the net's closing trigger finds the producer askable.
func TestSessionClosed_ClosingRearmsAProducerWhoseOnlyGapLeavesWithItsSession(t *testing.T) {
	control := refusedGapOfSession1(t)
	control.close(1)
	ct := control.m.byID[live]
	if ct.down || ct.retryAt != 0 || ct.refused {
		t.Fatalf("setup: the running machine did not rearm: down %v retryAt %v refused %v", ct.down, ct.retryAt, ct.refused)
	}

	f := refusedGapOfSession1(t)
	told := len(f.out.statuses)
	f.m.beginClosing()
	f.close(1)
	tr := f.m.byID[live]
	if tr.retryAt != 0 || tr.refused || tr.failures != 0 {
		t.Fatalf("the close left the backoff: retryAt %v refused %v failures %d", tr.retryAt, tr.refused, tr.failures)
	}
	if tr.down {
		t.Fatal("the close left the producer down that the running machine brings up")
	}
	if len(f.out.statuses) != told {
		t.Fatalf("the close told the outside of the producer coming up: %d -> %d statuses", told, len(f.out.statuses))
	}
	if !f.m.canRequest(tr, f.m.mono()) {
		t.Fatal("the net's trigger at the close finds the producer not askable")
	}
}

// A timed record that goes with the eighth later one leaves the lane that never received it
// the start it asked from: a loss of the lane's queue asks from there too, a recovery that
// reaches the lane from no later start clears it.
func TestRemember_EvictedTimedRecordStaysOwedByTheLaneThatNeverReceivedIt(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.advance(10 * time.Second)
	f.alive(live)
	tr := f.m.byID[live]
	ln := laneOf(f, 1, live)
	start := f.now().Add(-time.Minute)
	f.m.remember(tr, ended{requestID: 100, seq: 100, retry: retryRange{after: start}, undelivered: map[uuid.UUID]bool{sid(1): true}})
	for i := 1; i <= endedRemembered; i++ {
		f.m.remember(tr, ended{requestID: 100 + i, seq: uint64(100 + i), retry: retryRange{after: f.now()}})
	}
	if len(tr.ended) != endedRemembered || tr.ended[len(tr.ended)-1].requestID == 100 {
		t.Fatalf("setup: the record is still remembered: %+v", tr.ended)
	}
	if asked := f.m.heldAsked(tr, f.m.session(sid(1)), ln, f.now()); !slices.Contains(asked, start) {
		t.Fatalf("the starts the lane's queue may hold are %v, want %s among them", asked, fmtTime(start))
	}
	f.m.reachedBy(tr, &active{seq: 200, after: start.Add(time.Second)}, sid(1))
	if len(ln.owed) != 1 {
		t.Fatalf("a recovery from a later start cleared the owed start: %v", ln.owed)
	}
	f.m.reachedBy(tr, &active{seq: 201, after: start}, sid(1))
	if len(ln.owed) != 0 {
		t.Fatalf("a recovery from no later start left the owed start: %v", ln.owed)
	}
}

// laneHoldingATimedJump is two recovered sessions; the live producer opens a gap, session 2
// takes a delivery of it before the timed recovery completes, so its lane keeps the jump the
// completion gave it, and the checkpoint is a minute past where a loss of its queue would start.
func laneHoldingATimedJump(t *testing.T) *feed {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), 60)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.live(2, live, 0)
	f.advance(time.Second)
	f.unsubscribed(live)
	f.alive(pre)
	f.advance(time.Second)
	f.alive(live)
	l := f.lastSnapshot(live)
	if l.after.IsZero() || f.inFlight(live) == 0 {
		t.Fatalf("setup: no timed recovery in flight (%s)", fmtTime(l.after))
	}
	f.advance(time.Second)
	f.complete(l, 1, 2)
	ln := laneOf(f, 2, live)
	if len(ln.jumps) == 0 || ln.jumps[len(ln.jumps)-1].asked.fullSnapshot() {
		t.Fatalf("setup: the lane holds no timed jump: %+v", ln)
	}
	f.advance(2 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.m.settings.staleLimit = 12 * time.Second
	f.m.settings.staleWindow = time.Second
	return f
}

// i2: stale samples of the pre producer make the net reach its reset while session 2's lane of
// the live producer holds a timed completion's jump, so a loss of the queue would start before
// the lane's start (lossStart), and the reset's acceptance is queued at the close. The running
// reset opens the lane's gap from where the jump reaches, so the close publishes a point no
// later than that for the live producer.
func TestSettledClose_ResetTheNetWouldHaveMadeKeepsWhereALossOfTheQueueWouldStart(t *testing.T) {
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
	control := laneHoldingATimedJump(t)
	for _, d := range sequence(control) {
		runningHandles(control, d)
	}
	s := control.m.session(sid(2))
	if s.pending == nil {
		t.Fatal("setup: the running net did not start a reset")
	}
	jumpStart := control.m.lossStart(s, laneOf(control, 2, live))
	if ln := laneOf(control, 2, live); !jumpStart.Before(ln.start()) {
		t.Fatalf("setup: a loss starts at %s, not before the lane's start %s", fmtTime(jumpStart), fmtTime(ln.start()))
	}
	for _, p := range []int{pre, live} {
		if control.inFlight(p) != 0 {
			control.accept(control.lastSnapshot(p))
		}
	}
	if s.underway == 0 {
		t.Fatal("setup: the acceptance did not make the reset")
	}
	if g := laneOf(control, 2, live).gap; g == nil || g.from.After(jumpStart) {
		t.Fatalf("setup: the running reset's gap of the live lane starts at %+v, want no later than %s", g, fmtTime(jumpStart))
	}

	// the reset is pending when the close begins, or the net reaches it while closing
	for _, pending := range []bool{true, false} {
		f := laneHoldingATimedJump(t)
		facts := sequence(f)
		if pending {
			for _, d := range facts {
				runningHandles(f, d)
			}
			if f.m.session(sid(2)).pending == nil {
				t.Fatal("setup: the net did not start a reset")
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
		f.m.quietLanesAtClose()
		f.m.settleAtClose()
		f.m.publishResumePoints()
		point, ok := f.out.lastPoint(live)
		if !ok {
			t.Fatal("no point published")
		}
		if point.IsZero() || point.After(jumpStart) {
			t.Fatalf("pending at the close %v: the point is %s, after %s where the running reset's gap starts", pending, fmtTime(point), fmtTime(jumpStart))
		}
	}
}
