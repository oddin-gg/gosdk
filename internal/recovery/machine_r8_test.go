package recovery

import (
	"testing"
	"time"
)

// What a lane has proved stays: a genuine start folded into a gap of the safety net's, a
// checkpoint a completion moved after the lane's last take, a late alive not judged yet,
// and the checkpoint a delivery of a lost queue was taken at.

// netAbsorbsLateStart is a session on time again with a genuine late start of the prematch
// producer, waiting for the interval, when the net, stale on the live producer, asks for
// both producers before its reset: the late start goes into the net's gap. It returns the
// late start.
func netAbsorbsLateStart(t *testing.T) (*netFeed, time.Time) {
	t.Helper()
	f := upNet(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	l := laneOf(f.feed, 1, pre)
	tr := f.m.byID[pre]
	from := l.checkpoint.Add(-time.Minute)
	l.lateSet, l.lateFrom, l.genuine, l.lateAt = true, from, true, f.m.mono()
	tr.delayNotBefore = f.m.mono() + time.Hour
	before := f.calls()
	for second := 1; second <= 300 && f.calls() == before; second++ {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.aliveBoth()
		}
		at := f.now().Add(-oldAge)
		f.m.processed(sid(1), f.gen(1), live, at, at, f.stamp(), 0) // stale
		f.live(1, pre, time.Second)                                 // on time
		f.m.tick()
	}
	expect(t, f.m.session(sid(1)).pending != nil, true, "a reset waiting for the API")
	expect(t, l.lateSet, false, "the late start went into the net's gap")
	tr.delayNotBefore = 0
	return f, from
}

// The net's reset that is not made, its preflight refused or cancelled, gives the genuine
// late start it took in back to the lane: the producer stays down, and the lane asks for it
// once it is on time.
func TestNet_ResetNotMadeLeavesTheGenuineLateStartItTookIn(t *testing.T) {
	for _, how := range []string{"refused", "cancelled by a lost channel"} {
		t.Run(how, func(t *testing.T) {
			f, from := netAbsorbsLateStart(t)
			l := laneOf(f.feed, 1, pre)
			preflight := f.lastSnapshot(pre)
			if how == "refused" {
				f.refuse(preflight)
			} else {
				f.open(2, all)
				f.lost(2) // another session's channel: the reset waiting for the API is dropped
				f.refuse(preflight)
			}
			expect(t, f.m.session(sid(1)).pending == nil, true, "no reset pending")
			kept := (l.lateSet && l.genuine && !l.lateFrom.After(from)) || (l.gap != nil && l.gap.fromLate && !l.gap.from.After(from))
			expect(t, kept, true, "the genuine late start is the lane's again, as its late start or its delay gap")
			expectDown(t, f.feed, pre, true, "down")
			if how != "refused" {
				f.reopened(2)
			}
			for range 120 {
				f.clock.advance(time.Second)
				if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
					f.aliveBoth()
				}
				f.live(1, pre, time.Second)
				f.live(1, live, time.Second)
				f.m.tick()
			}
			asked := false
			for _, c := range f.snapshots(pre) {
				asked = asked || (c.requestID > preflight.requestID && !c.after.IsZero() && !c.after.After(from))
			}
			expect(t, asked, true, "a fresh recovery from the late start, after the preflight")
		})
	}
}

// A completion after a lane's last take moves its checkpoint; a delivery of another
// producer that the session takes afterwards does not take away the checkpoint the quiet
// lane had at that last take.
func TestDelay_DeliveryOfAnotherProducerLeavesAQuietLaneItsStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	start := laneOf(f, 1, pre).checkpoint
	f.clock.advance(2 * time.Second)
	f.alive(pre)
	f.unsubscribed(pre)
	f.clock.advance(3 * time.Second)
	f.complete(f.lastSnapshot(pre), 1) // its marker only: nothing of the prematch producer taken
	l := laneOf(f, 1, pre)
	expect(t, l.checkpoint.After(start), true, "the completion moved the checkpoint")
	f.clock.advance(time.Second)
	f.live(1, live, 0) // the live producer's: the session settles past the completion
	quietFor(f, 16*time.Second)
	expect(t, l.lateSet, true, "a quiet start")
	expectTime(t, l.lateFrom, start, "the checkpoint at its last take")
}

// A late alive held and not judged keeps the producer down for the processing delay, as a
// late start does, though a newer sample says the lane is on time.
func TestDelay_HeldLateAliveKeepsTheProducerDown(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	expectDown(t, f, pre, false, "up")
	f.clock.advance(time.Second)
	f.alive(pre)
	heldLateAlive(f)
	f.clock.advance(10 * time.Millisecond)
	f.m.sessionAlive(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), true, true) // held, on time
	l := laneOf(f, 1, pre)
	expect(t, len(l.held), 1, "the late alive waits for its judgement")
	f.advance(10 * time.Millisecond)
	expectDown(t, f, pre, true, "down for the late alive not judged")
}

// A channel loss handled before a late delivery of the lost queue, and after a completion
// the session took after that delivery: the loss's gap starts at the checkpoint the
// delivery was taken at, before the completion moved it, since the delivery, of a queue
// that is gone when it is handled, can no longer say so.
func TestDelay_LossHandledBeforeALateDeliveryOfItsQueueStartsBeforeTheCompletion(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	finished := laneOf(f, 1, pre).checkpoint
	quietFor(f, 15*time.Second, 2) // session 1 takes nothing
	f.lost(2)
	f.reopened(2)
	f.alive(pre)
	r := f.lastSnapshot(pre)
	expect(t, r.after.After(finished), true, "a recovery from after session 1's checkpoint")
	taken := f.stamp() // session 1 takes a late message, handled later
	at := taken.Wall().Add(-lateBy)
	f.clock.advance(10 * time.Millisecond)
	f.complete(r, 1, 2) // and the marker after it, handled first
	l := laneOf(f, 1, pre)
	expect(t, l.checkpoint.After(finished), true, "the completion moved the checkpoint")
	f.lost(1)
	f.m.processed(sid(1), 1, pre, at, at, taken, 0) // of the lost queue
	expect(t, l.gap != nil && !l.gap.from.After(finished), true, "the loss's gap starts before the completion")
}

// The same, the lane having taken an on-time alive after the completion while the late
// message was still held: its last take is after the completion, and only what the session
// has reported (session.settled), before it, says where the loss's gap must start.
func TestDelay_LossAfterAHeldAliveStartsWhereTheDeliveryNotReportedWasTaken(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	finished := laneOf(f, 1, pre).checkpoint
	quietFor(f, 15*time.Second, 2) // session 1 takes nothing
	f.lost(2)
	f.reopened(2)
	f.alive(pre)
	r := f.lastSnapshot(pre)
	taken := f.stamp() // session 1 takes a late message, not reported yet
	f.clock.advance(10 * time.Millisecond)
	f.complete(r, 1, 2) // and the marker after it, handled first
	f.clock.advance(10 * time.Millisecond)
	// an on-time alive taken while the message is held
	f.m.sessionAlive(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), true, true)
	l := laneOf(f, 1, pre)
	s := f.m.session(sid(1))
	expect(t, l.lastAt > taken.Mono() && s.settled < taken.Mono(), true, "the last take after the completion, the session settled before the delivery")
	f.lost(1)
	expect(t, l.gap != nil && !l.gap.from.After(finished), true, "the loss's gap starts before the completion")
}

// A marker the actor handled ends the time of the replayed message before it also for a
// look at the clock before the next message: the silence after it is not the replay's.
func TestReplay_TickCountsNoReplayTimePastAMarkerAlreadyHandled(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.live(1, pre, 0)
	waitUnticked(f, 19800*time.Millisecond)
	f.processed(1, live, f.now().Add(-time.Hour), id)
	f.clock.advance(100 * time.Millisecond)
	f.snapshotComplete(1, live, id)
	f.clock.advance(600 * time.Millisecond)
	f.m.tick() // 20.5 s of silence, 0.1 s of it replay
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "a genuine quiet start")
}

// A reset not made while the lane, its start folded into the net's gap, is late again: the
// start goes back into the lane's late start, and nothing is asked into the backlog.
func TestNet_ResetNotMadeWhileTheLaneIsLateAgainAsksNothing(t *testing.T) {
	f, from := netAbsorbsLateStart(t)
	l := laneOf(f.feed, 1, pre)
	tr := f.m.byID[pre]
	f.clock.advance(time.Second)
	f.live(1, pre, lateBy) // late again, the net's gap still waiting
	f.refuse(f.lastSnapshot(pre))
	tr.retryAt, tr.delayNotBefore = 0, 0 // nothing holds a request back by time
	before := len(f.snapshots(pre))
	f.aliveBoth() // a request may go out now, before the next tick
	expectCalls(t, f.feed, pre, before, "nothing asked into the backlog")
	expect(t, l.lateSet && l.genuine, true, "a genuine late start")
	expect(t, !l.lateFrom.After(from), true, "from the start the net's gap took in")
}

// A preflight of the net that took in a genuine late start, whose marker the session takes
// before the reset is made: the marker cancels the reset, the preflight completes, and it
// covered the start. Nothing more is asked for it.
func TestNet_PreflightCompletedAfterItsMarkerCancelledTheResetCoversTheLateStart(t *testing.T) {
	f, from := netAbsorbsLateStart(t)
	l := laneOf(f.feed, 1, pre)
	preflight := f.lastSnapshot(pre)
	expect(t, !preflight.after.After(from), true, "the preflight starts at the late start")
	f.accept(preflight)
	f.snapshotComplete(1, pre, preflight.requestID) // before the live producer's preflight is accepted
	expect(t, f.m.session(sid(1)).pending == nil, true, "the reset is cancelled")
	expect(t, f.m.byID[pre].active == nil, true, "the preflight completed")
	expect(t, l.lateSet || l.gap != nil, false, "the late start is covered")
	for range 120 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.aliveBoth()
		}
		f.live(1, pre, time.Second)
		f.live(1, live, time.Second)
		f.m.tick()
	}
	for _, c := range f.snapshots(pre) {
		if c.requestID > preflight.requestID {
			t.Fatalf("recovery %d of the prematch producer from %s asked after the preflight covered the start", c.requestID, fmtTime(c.after))
		}
	}
}

// A delay gap that no recovery claims any more (the net's preflight that kept it was refused,
// say) beside a late start the lane took since: no request before the next tick sends it
// into the backlog, and the tick takes it back into the late start.
func TestDelay_DelayGapBesideALateStartIsNotAskedForBetweenTicks(t *testing.T) {
	f, from := lateLane(t) // a genuine late start, at from
	l := laneOf(f, 1, pre)
	tr := f.m.byID[pre]
	earlier := from.Add(-time.Minute)
	l.gap = f.m.openGap(nil, earlier, false, causeProcessingDelay) // the gap of an earlier spell, left unclaimed
	l.gap.fromLate, l.gap.lateFrom, l.gap.onlyLate = true, earlier, true
	tr.retryAt, tr.delayNotBefore = 0, 0 // nothing holds a request back by time
	before := len(f.snapshots(pre))
	f.alive(pre) // a request may go out now, before the next tick
	expectCalls(t, f, pre, before, "nothing asked into the backlog")
	f.m.tick()
	expect(t, l.gap == nil && l.lateSet && l.genuine, true, "the tick takes the gap back into the late start")
	expectTime(t, l.lateFrom, earlier, "the earliest start")
}

// A queue lost between two ticks, its lane quiet since a completion moved the checkpoint
// past its last take and deliveries of another producer since: the loss's gap starts at the
// checkpoint of the lane's last take, which no tick has made a late start yet.
func TestDelay_QueueLostBetweenTicksStartsAtTheQuietLanesLastTake(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	start := laneOf(f, 1, pre).checkpoint
	f.clock.advance(2 * time.Second)
	f.alive(pre)
	f.unsubscribed(pre)
	f.clock.advance(3 * time.Second)
	f.complete(f.lastSnapshot(pre), 1) // its marker only
	f.clock.advance(time.Second)
	f.live(1, live, 0) // the session settles past the completion
	waitUnticked(f, 16*time.Second)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "no tick has found the lane quiet")
	f.lost(1)
	expectTime(t, l.gap.from, start, "the loss's gap starts at the checkpoint of its last take")
}

// The net approves a reset by the start the reset's loss will open its gap from: a lane
// whose checkpoint a completion moved, with what it had at its last take still needed,
// starts there, and that is what the window check reads.
func TestNet_WindowCheckReadsTheStartTheResetsLossUses(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	f.live(1, pre, 0)
	l := laneOf(f.feed, 1, pre)
	edge, _ := f.m.windowStart(f.m.byID[pre])
	// a completion after its last take moved the checkpoint on from inside the margin
	l.jump(f.m.mono()+time.Second, starts(nil).with(edge.Add(-time.Minute)), nil, repeatStart{}, l.checkpoint, l.checkpoint, false)
	l.jumps[len(l.jumps)-1].from = edge.Add(time.Minute)
	l.jumps[len(l.jumps)-1].before = edge.Add(time.Minute)
	f.clock.advance(2 * time.Second)
	expect(t, l.start().After(edge.Add(resetWindowMargin)), true, "the lane's start is well inside the window")
	_, outside := f.m.producerOutsideWindow(f.m.session(sid(1)), f.m.catalog.enabled)
	expect(t, outside, true, "outside the window by the start the reset's loss uses")
	f.lost(1)
	expectTime(t, l.gap.from, edge.Add(time.Minute), "where the loss's gap starts")
}

// Two losses of the connection, each followed by its replacement queue's announcement: a
// late delivery of the queue the second loss took, handled after it, is of a dead queue and
// is no evidence of the lane's lateness.
func TestDelay_DeliveryOfTheQueueASecondReconnectLostIsNoEvidence(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	for range 2 {
		f.connectionDown()
		f.m.connectionUp()
		// the transport announces the queue bound in place of the lost one
		f.m.channelReopened(sid(1), f.gen(1))
		f.alive(pre)
		f.complete(f.lastSnapshot(pre), 1)
		f.runWithAlives(10 * time.Second)
	}
	taken := f.stamp()
	lostGen := f.gen(1)
	f.connectionDown()
	at := taken.Wall().Add(-lateBy)
	f.m.processed(sid(1), lostGen, pre, at, at, taken, 0)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "a late start from a delivery of the lost queue")
}
