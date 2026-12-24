package recovery

import (
	"testing"
	"time"
)

// lateOverAFullInFlight: session 2 is late (its lane keeps a late start), then session 1 loses its
// queue, which asks a full snapshot that is in flight and not yet complete.
func lateOverAFullInFlight(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	f.live(2, pre, 40*time.Second)
	l := f.m.session(sid(2)).lane(pre)
	if !l.lateSet || !l.genuine {
		t.Fatalf("setup: session 2 is not genuinely late")
	}
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	p := f.lastSnapshot(pre)
	if len(f.snapshots(pre)) != 2 || !p.after.IsZero() {
		t.Fatalf("setup: the second request is %d, a start %s", len(f.snapshots(pre)), fmtTime(p.after))
	}
	if l.lateAsked.fullSnapshot() {
		t.Fatalf("setup: the late lane already holds the zero: %v", l.lateAsked)
	}
	return f, p
}

// catchUp has session 2 take on time and the machine tick until the lane's late start has become
// a gap (and no later), the full snapshot still in flight.
func catchUp(t *testing.T, f *feed, p snapshotRequest) {
	t.Helper()
	l := f.m.session(sid(2)).lane(pre)
	for range 600 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
			f.sessionAlive(2, pre)
			f.sessionAlive(1, pre)
		}
		f.live(2, pre, 0)
		f.m.tick()
		if l.gap != nil {
			break
		}
	}
	if l.gap == nil || l.lateSet {
		t.Fatalf("setup: the lane did not catch up into a gap (late %v)", l.lateSet)
	}
	if a := f.m.byID[pre].active; a == nil || a.requestID != p.requestID {
		t.Fatalf("setup: the full snapshot is no longer in flight")
	}
}

// A lane late while a full snapshot is asked, on time again before it completes: the gap it opens
// asks the full snapshot again while it is in flight. A completion settles that zero and the
// request after is timed; a refusal or a loss leaves the zero and asks a full snapshot again.
func TestFullAgain_LateLaneCatchesUpDuringAFullSnapshot(t *testing.T) {
	for _, end := range []string{"complete", "refused", "lost"} {
		f, p := lateOverAFullInFlight(t)
		catchUp(t, f, p)
		l := f.m.session(sid(2)).lane(pre)
		if !l.gap.asked.fullSnapshot() {
			t.Errorf("%s: the gap of the lane that caught up asks %v, want the full snapshot in flight", end, l.gap.asked)
		}
		switch end {
		case "complete":
			f.complete(p, 1, 2)
		case "refused":
			f.refuse(p)
		case "lost":
			f.accept(p)
			f.lost(1)
			f.reopened(1)
			f.alive(pre)
		}
		n := askedAfter(t, f, pre, p)
		if end == "complete" {
			if n.after.IsZero() {
				t.Errorf("complete: the request after is a full snapshot, want a timed start")
			}
		} else if !n.after.IsZero() {
			t.Errorf("%s: the request after is a start %s, want a full snapshot", end, fmtTime(n.after))
		}
		checkResume(t, f, pre, end)
	}
}

// A lane that took a replayed message of a full snapshot, then its marker, and then an alive: the
// alive settles the completion's jump, so a loss of the queue right after it asks a timed start,
// not a second full snapshot over what the session has (i2).
func TestFullAgain_AliveAfterTheCompleteSettlesTheJump(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	p := f.lastSnapshot(pre)
	if !p.after.IsZero() {
		t.Fatalf("setup: the first request is a start %s", fmtTime(p.after))
	}
	f.accept(p)
	f.advance(time.Second)
	f.processed(1, pre, f.now(), p.requestID)
	f.advance(time.Second)
	f.complete(p, 1)
	f.complete(f.lastSnapshot(live), 1)
	l := f.m.session(sid(1)).lane(pre)
	if len(l.jumps) == 0 || !l.jumps[0].asked.fullSnapshot() {
		t.Fatalf("setup: the lane keeps no jump of the full snapshot: %v", l.jumps)
	}
	f.advance(time.Second)
	f.alive(pre)
	f.sessionAlive(1, pre)
	if len(l.jumps) != 0 {
		t.Fatalf("the alive taken after the completion leaves its jump: %v", l.jumps)
	}
	n := nextRequestAfterLoss(t, f, 1, p)
	if n.after.IsZero() {
		t.Errorf("the request after a loss of a settled session is a full snapshot, want a timed start")
	}
}

// rewindUnderAFullSnapshot: the producer has recovered; the client sets a start (a rewind, which
// asks nothing by itself); a loss of the session's queue right after the full snapshot completed
// asks another full snapshot, which covers the rewind; the client then sets an earlier start,
// which renumbers the rewind the full snapshot covers (i10).
func rewindUnderAFullSnapshot(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	first := f.lastSnapshot(pre)
	f.accept(first)
	f.advance(time.Second)
	// the session took a message of the snapshot before its marker and nothing after it: a loss
	// of its queue then may have dropped the replay behind that take, so it asks a full snapshot
	f.processed(1, pre, f.now(), first.requestID)
	f.advance(time.Second)
	f.complete(first, 1)
	f.complete(f.lastSnapshot(live), 1)
	f.advance(10 * time.Second)
	tr := f.m.byID[pre]
	cur := f.m.currentPoint(tr)
	f.m.rewind(pre, cur.Add(-2*time.Second), f.stamp())
	if tr.rewind == nil {
		t.Fatalf("setup: the producer has no rewind")
	}
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	p := f.lastSnapshot(pre)
	if !p.after.IsZero() || tr.active == nil || tr.active.requestID != p.requestID || tr.rewind.seq > tr.active.covers {
		t.Fatalf("setup: no full snapshot covers the rewind (active %v, start %s)", tr.active != nil, fmtTime(p.after))
	}
	f.advance(time.Second)
	f.m.rewind(pre, f.m.currentPoint(tr).Add(-time.Second), f.stamp())
	if tr.rewind.renumberedFrom != tr.active || tr.rewind.asked.fullSnapshot() {
		t.Fatalf("setup: the rewind is not renumbered with its zero deferred: %+v", tr.rewind)
	}
	return f, p
}

// The rewind a full snapshot covered and a later start renumbered keeps no zero while the full
// snapshot is in flight, has it back when that is refused (the next request is a full snapshot),
// and has none, and no deferral, when it completes: nothing asks a full snapshot after it.
func TestFullAgain_RewindUnderAFullSnapshot(t *testing.T) {
	for _, end := range []string{"refused", "complete"} {
		f, p := rewindUnderAFullSnapshot(t)
		tr := f.m.byID[pre]
		switch end {
		case "refused":
			f.refuse(p)
			if g := tr.rewind; g == nil || !g.asked.fullSnapshot() || g.renumberedFrom != nil {
				t.Fatalf("refused: the rewind %+v, want the zero back and no deferral", g)
			}
			if n := askedAfter(t, f, pre, p); !n.after.IsZero() {
				t.Errorf("refused: the request after is a start %s, want a full snapshot", fmtTime(n.after))
			}
		case "complete":
			f.accept(p)
			f.complete(p, 1)
			if g := tr.rewind; g != nil && (g.asked.fullSnapshot() || g.renumberedFrom != nil) {
				t.Fatalf("complete: the rewind %+v keeps a zero or a deferral", g)
			}
			if f.m.asksFullSnapshot(tr) {
				t.Errorf("complete: a full snapshot is still asked for")
			}
		}
		checkResume(t, f, pre, end)
	}
}

// heldLateOldAlive is an alive the session took now that is 40 s old by the producer's clock, while
// a message it handed to the client has not settled: it is held, to be judged at the next settle.
func heldLateOldAlive(f *feed, n int) {
	at := f.now().Add(-40 * time.Second)
	f.m.sessionAlive(sid(n), f.gen(n), pre, at, at, f.stamp(), true, true)
}

// A late alive held until the session settles is judged against the completions of the full
// snapshot as of its take: a completed full snapshot keeps no zero in the late start, whether it
// completed before the take or after it.
func TestFullAgain_HeldLateAliveIsJudgedAgainstTheJumpsAfterItsTake(t *testing.T) {
	for _, order := range []string{"complete first", "alive first"} {
		f := newFeedWith(t, defaultSettings(), statefulWindow)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		p := f.lastSnapshot(pre)
		f.accept(p)
		f.advance(time.Second)
		f.processed(1, pre, f.now(), p.requestID)
		f.advance(time.Second)
		l := f.m.session(sid(1)).lane(pre)
		if order == "alive first" {
			f.alive(pre)
			heldLateOldAlive(f, 1)
			f.advance(time.Second)
		}
		f.complete(p, 1)
		f.complete(f.lastSnapshot(live), 1)
		f.advance(time.Second)
		f.alive(pre)
		if order == "complete first" {
			heldLateOldAlive(f, 1)
			f.advance(time.Second)
		}
		if len(l.held) != 1 || len(l.jumps) != 1 || l.lateSet {
			t.Fatalf("%s: setup: held %d, jumps %d, late %v", order, len(l.held), len(l.jumps), l.lateSet)
		}
		f.live(1, pre, 0) // settles the session through the alive
		if !l.lateSet || len(l.held) != 0 {
			t.Fatalf("%s: the held alive was not judged (late %v, held %d)", order, l.lateSet, len(l.held))
		}
		if l.lateAsked.fullSnapshot() {
			t.Errorf("%s: the late start asks the full snapshot: %v", order, l.lateAsked)
		}
	}
}

// The lane keeps the zero of the oldest jump when the jumps are joined past maxJumps (the
// session settles nothing): a delivery taken between them starts further back, and the full
// snapshot the oldest one stands for is asked until the joined jump is settled.
func TestFullAgain_JoinedJumpsKeepTheZero(t *testing.T) {
	var l lane
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	l.jump(time.Second, starts(nil).with(time.Time{}), starts(nil).with(time.Time{}), repeatStart{}, l.checkpoint, l.checkpoint, false)
	for i := range maxJumps {
		l.jump(time.Duration(i+2)*time.Second, starts(nil).with(base.Add(time.Duration(i)*time.Minute)), starts(nil).with(base.Add(time.Duration(i)*time.Minute)), repeatStart{}, l.checkpoint, l.checkpoint, false)
	}
	if len(l.jumps) != maxJumps {
		t.Fatalf("%d jumps, want %d", len(l.jumps), maxJumps)
	}
	if !l.jumps[0].asked.fullSnapshot() || !l.jumps[0].unfinished.fullSnapshot() {
		t.Errorf("the joined jump asks %v and %v, want the zero of the oldest", l.jumps[0].asked, l.jumps[0].unfinished)
	}
}

// A reset the net does not make gives the late start a lane folded into the net's gap back with
// what the gap asked for (dropPending), the zero of a full snapshot the lane's queue held
// included: the lane's late start asks it as before the net's gap.
func TestFullAgain_CancelledResetGivesTheLateStartItsStartsBack(t *testing.T) {
	f := upWith(t, all)
	s := f.m.session(sid(1))
	l := s.lane(pre)
	l.jumps = nil // the completion's jump would hold the zero by itself (heldAsked)
	late := f.now().Add(-time.Minute)
	l.gap = &gap{from: late, fromLate: true, lateFrom: late, pendingReset: true, seq: 99, asked: starts(nil).with(time.Time{}).with(late)}
	s.pending = &pendingReset{asked: map[int]*active{}, producerID: pre}
	f.m.dropPending(s)
	if l.gap != nil || !l.lateSet {
		t.Fatalf("gap %v, late %v: want the late start back and no gap", l.gap, l.lateSet)
	}
	if !l.lateAsked.fullSnapshot() {
		t.Errorf("the late start asks %v, want the zero the net's gap held", l.lateAsked)
	}
}

// The gap a late lane opened while a full snapshot was in flight completes for the lane: the
// completion closes the gap and its zero, nothing asks a full snapshot after it, and the next
// loss of the session is timed (complete).
func TestFullAgain_CompletionClosesTheLateLanesGap(t *testing.T) {
	f, p := lateThroughAFullSnapshot(t)
	l := f.m.session(sid(2)).lane(pre)
	n := len(f.snapshots(pre))
	if !f.bothTake(120, 0, func() bool { return len(f.snapshots(pre)) > n }) {
		t.Fatalf("no request once the lane is on time again")
	}
	next := f.lastSnapshot(pre)
	if next.requestID == p.requestID || next.after.IsZero() || l.gap == nil || l.gap.asked.fullSnapshot() {
		t.Fatalf("setup: the request after is %d, start %s, gap %+v", next.requestID, fmtTime(next.after), l.gap)
	}
	f.accept(next)
	f.complete(next, 1, 2)
	tr := f.m.byID[pre]
	if l.gap != nil || l.lateSet || len(l.lateAsked) != 0 || f.m.asksFullSnapshot(tr) {
		t.Errorf("a zero is left after the completion: gap %+v late %v starts %v", l.gap, l.lateSet, l.lateAsked)
	}
	f.bothTake(15, 0, nil) // both sessions take on, which settles the jumps
	if after := nextRequestAfterLoss(t, f, 2, next); after.after.IsZero() {
		t.Errorf("the loss after the completion is a full snapshot, want a timed start")
	}
}
