package recovery

import (
	"fmt"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// A session that processes a producer late may lose messages to the broker's queue
// length limit, and nothing refills them. The machine keeps where the lane was
// first found late and, once it is on time again, asks for a recovery from there.
// While it is late it asks for nothing: the snapshot would land behind the backlog
// and could be dropped from the queue with it.

const lateBy = 25 * time.Second

// lateLane is a started feed with the first recoveries complete and session 1's lane
// of the prematch producer found late, at its checkpoint: the point returned.
func lateLane(t *testing.T) (*feed, time.Time) {
	t.Helper()
	f := upWith(t, all)
	// the messages are generated after the first recoveries ended
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	l := f.m.session(sid(1)).lane(pre)
	expect(t, l.late, true, "the lane is late")
	expect(t, l.lateSet, true, "the lane keeps where it was late from")
	return f, l.lateFrom
}

func laneOf(f *feed, n, p int) *lane { return f.m.session(sid(n)).lane(p) }

// lateFor keeps the lane late for d, a message and an alive a second.
func lateFor(f *feed, d time.Duration) {
	for range int(d / time.Second) {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.live(1, pre, lateBy)
		f.m.tick()
	}
}

func TestDelay_LateLaneAsksNothingAndKeepsWhereItBegan(t *testing.T) {
	f, from := lateLane(t)
	first := laneOf(f, 1, pre).checkpoint
	expectTime(t, from, first, "where the lane began to be late: its checkpoint then")
	before := f.m.counters.requested
	lateFor(f, 10*time.Minute)
	expectTime(t, laneOf(f, 1, pre).lateFrom, from, "the start stays while the lane is late")
	expect(t, laneOf(f, 1, pre).checkpoint.After(from), true, "the checkpoint moved on")
	expect(t, laneOf(f, 1, pre).gap == nil, true, "no gap while it is late")
	expect(t, f.m.counters.requested, before, "no recovery for a permanently slow consumer")
	expectDown(t, f, pre, true, "down for the delay all the while")
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "cause")
	expect(t, f.m.byID[pre].failures, 0, "failures")
}

func TestDelay_OnTimeAgainAsksFromWhereTheLaneBeganAndStaysDownUntilItCompletes(t *testing.T) {
	f, from := lateLane(t)
	lateFor(f, 30*time.Second)
	before := len(f.snapshots(pre))
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "one recovery once on time")
	r := f.lastSnapshot(pre)
	expectTime(t, r.after, from, "it starts where the lane began to be late")
	expect(t, laneOf(f, 1, pre).lateSet, false, "the start is used")
	still := f.lastStatus(pre)
	expect(t, still.down, true, "down until it completes")
	expect(t, still.cause, causeProcessingDelay, "cause")
	expect(t, still.delayed, false, "delayed")
	// later ticks, the lane on time and the snapshot outstanding: still down, nothing told
	told := len(f.statusesOf(pre))
	f.runWithAlives(5 * time.Second)
	expect(t, f.isDown(pre), true, "down until it completes")
	expect(t, len(f.statusesOf(pre)), told, "no status change before the completion")

	f.complete(r, 1)
	up := f.lastStatus(pre)
	expect(t, up.down, false, "up")
	expect(t, up.cause, causeRecoveryCompleted, "cause")
	expect(t, up.reason(), types.ReturnedFromInactivityProducerStatusReason, "reason")
	expect(t, laneOf(f, 1, pre).gap == nil, true, "the gap is closed")
}

// A regular gap on a late lane is asked for as it is, and leaves where the lane was
// late from: once on time it asks for what the lateness may have dropped.
func TestDelay_RegularGapAskedWhileLateLeavesTheLateStartAndASecondRecoveryFollows(t *testing.T) {
	f, from := lateLane(t)
	lateFor(f, 40*time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	expect(t, r.after.After(from), true, "the recovery of the regular gap starts at its own gap, later")
	f.complete(r, 1)
	expect(t, laneOf(f, 1, pre).lateSet, true, "the late start stays")
	expectDown(t, f, pre, true, "still late")
	before := len(f.snapshots(pre))
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "a second recovery once on time")
	expectTime(t, f.lastSnapshot(pre).after, from, "from where the lane was late")
}

// The net starts with a late lane; its recovery before the reset and the one after it
// start where the lane was late from, and what the lane kept is used up.
func TestDelay_LateLaneDoesNotStopTheNetAndTheNetStartsAtTheLateStart(t *testing.T) {
	f := &netFeed{feed: upWith(t, all)}
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	from := laneOf(f.feed, 1, pre).lateFrom
	lateFor(f.feed, 40*time.Second)
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	expect(t, f.m.session(sid(1)).pending != nil, true, "the net asked, though the lane is late")
	preflight := f.lastSnapshot(pre)
	expectTime(t, preflight.after, from, "the net's recovery starts where the lane was late from")
	expect(t, preflight.after.Before(laneOf(f.feed, 1, pre).checkpoint), true, "earlier than the checkpoint")
	f.accept(preflight)
	f.accept(f.lastSnapshot(live))
	expectSessions(t, f.resetSessions(), []int{1}, "resets")
	l := laneOf(f.feed, 1, pre)
	expect(t, l.lateSet, false, "the reset used the start up")
	expectTime(t, l.gap.from, from, "the gap the reset opens starts there")
	f.resetDone()
	follow := f.lastSnapshot(pre)
	expectTime(t, follow.after, from, "the recovery after the reset starts there too")
	expect(t, follow.requestID != preflight.requestID, true, "a new one")
}

// The net's recovery that is cancelled leaves what the lane kept.
func TestDelay_ReserveOfACancelledNetKeepsTheLateStart(t *testing.T) {
	f := &netFeed{feed: upWith(t, all)}
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	from := laneOf(f.feed, 1, pre).lateFrom
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	f.refuse(f.lastSnapshot(pre))
	expect(t, f.m.session(sid(1)).pending == nil, true, "the reset is not made")
	l := laneOf(f.feed, 1, pre)
	expect(t, l.lateSet, true, "the start stays")
	expectTime(t, l.lateFrom, from, "the same start")
}

func TestDelay_ChannelLossTakesTheLateStartIntoTheGap(t *testing.T) {
	f, from := lateLane(t)
	lateFor(f, 40*time.Second)
	f.lost(1)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "the queue with the backlog is gone")
	expectTime(t, l.gap.from, from, "the gap starts where the lane was late from, earlier than the checkpoint")
	expect(t, l.checkpoint.After(from), true, "the checkpoint moved on")
	f.reopened(1)
	expectTime(t, f.lastSnapshot(pre).after, from, "the recovery starts there")
}

func TestDelay_ResumePointIsLoweredByTheLateStart(t *testing.T) {
	f, from := lateLane(t)
	lateFor(f, 30*time.Second)
	point, ok := f.resume(pre)
	expect(t, ok, true, "a resume point")
	expectTime(t, point, from, "the point a client restarts from: where the lane was late from")
	expect(t, laneOf(f, 1, pre).checkpoint.After(from), true, "the checkpoint is later")
}

// A session that closes takes its lane with it, the late start too, as its gap.
func TestDelay_ClosedSessionTakesItsLateStartWithIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.live(2, pre, 0)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	from := laneOf(f, 1, pre).lateFrom
	point, _ := f.resume(pre)
	expectTime(t, point, from, "the late lane holds the point back")
	f.advance(time.Second)
	f.live(2, pre, 0)
	f.close(1)
	f.advance(10 * time.Millisecond)
	point, _ = f.resume(pre)
	expect(t, point.After(from), true, "the point moves on once the session is gone")
	expectDown(t, f, pre, false, "nothing is late any more")
}

// Lateness found while the feed closes sets the start; nothing else happens, and a lane
// on time again opens no gap then.
func TestDelay_ClosingKeepsTheEarliestStartAndOpensNoGap(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.m.beginClosing()
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "lateness found while closing sets the start")
	from := l.lateFrom
	point, _ := f.resume(pre)
	expectTime(t, point, from, "the resume point goes back to it")
	before := len(f.out.calls)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, l.gap == nil, true, "no gap while closing")
	expect(t, len(f.out.calls), before, "no request while closing")
	expectTime(t, l.lateFrom, from, "the start is kept")
	f.advance(time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expectTime(t, l.lateFrom, from, "the earliest start while it turns late again")
}

func TestDelay_DisabledProducerKeepsTheStartAndAsksWhenEnabledAndOnTime(t *testing.T) {
	f, from := lateLane(t)
	f.cat.disabled[pre] = true
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(time.Second)
	before := len(f.snapshots(pre))
	l := laneOf(f, 1, pre)
	expect(t, l.gap == nil, true, "no gap while disabled")
	expect(t, l.lateSet, true, "the start is kept")
	expect(t, len(f.snapshots(pre)), before, "no request while disabled")
	delete(f.cat.disabled, pre)
	f.advance(time.Second)
	expect(t, len(f.snapshots(pre)), before+1, "asked once enabled and on time")
	expectTime(t, f.lastSnapshot(pre).after, from, "from where the lane was late")
}

// A sample taken while a recovery of the producer is in flight still says the session
// is late for the producer's status, as it always did, but sets no start: nothing is
// asked for what a replay delays.
func TestDelay_SampleInFlightIsLateForTheStatusButSetsNoStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.late, true, "late for the status")
	expect(t, f.m.byID[pre].delayed, true, "the flag")
	expect(t, l.lateSet, false, "no start")
}

// A long replay delays the live messages queued behind it. Right after it the lane is
// late for the status, as it always was, until it has worked through them; no start is
// set, no second recovery asked, and the failure count stays.
func TestDelay_MessagesQueuedBehindAReplayAreLateForTheStatusButAskNothing(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	// the replay takes a minute: what is generated meanwhile queues behind it
	queued := f.now()
	f.runWithAlives(time.Minute)
	f.complete(r, 1)
	tr := f.m.byID[pre]
	before := len(f.snapshots(pre))
	for range 5 {
		f.advance(time.Second)
		// generated a minute ago, before the recovery completed
		at := queued.Add(f.now().Sub(queued) / 4)
		f.processed(1, pre, at, 0)
	}
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.late, true, "late for the status while it works through the queue")
	expectDown(t, f, pre, true, "down for the delay, as it always was")
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "cause")
	expect(t, l.lateSet, false, "no start")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expectDown(t, f, pre, false, "up once on time, with no recovery")
	expect(t, f.lastStatus(pre).cause, causeDelayStabilized, "cause")
	expect(t, len(f.snapshots(pre)), before, "no second recovery")
	expect(t, tr.failures, 0, "failures")
	// messages generated after the completion that are late set the start, there
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet, true, "a start from a message generated after the completion")
	expectTime(t, l.lateFrom, l.checkpoint, "at the checkpoint then")
}

// A lane that takes nothing for longer than the limit while alives flow sets the start,
// unless a recovery is in flight; after its replay, once the silence has lasted longer
// than the limit since the replay ended.
func TestDelay_QuietLaneSetsTheStartOutsideARecoveryOnly(t *testing.T) {
	quiet := func(f *feed) {
		for range 30 {
			f.clock.advance(time.Second)
			if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
				f.alive(pre)
				f.alive(live)
			}
			f.m.tick()
		}
	}
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	quiet(f)
	expect(t, laneOf(f, 1, pre).late, true, "late for the status in flight")
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start in flight")
	f.complete(r, 1)
	f.advance(time.Second)
	expect(t, laneOf(f, 1, pre).lateSet, false, "the silence so far is the replay's")
	quiet(f)
	expect(t, laneOf(f, 1, pre).lateSet, true, "the start once the silence outlasts the replay by the limit")

	g := upWith(t, all)
	g.runWithAlives(30 * time.Second)
	g.live(1, pre, 0)
	quiet(g)
	expect(t, laneOf(g, 1, pre).lateSet, true, "the start of a quiet lane")
	expectTime(t, laneOf(g, 1, pre).lateFrom, laneOf(g, 1, pre).checkpoint, "its checkpoint")
}

// A recovery that covered no late lane's gap resets the failures, as before.
func TestDelay_PlainCompletionResetsTheFailures(t *testing.T) {
	f := upWith(t, all)
	tr := f.m.byID[pre]
	f.unsubscribed(pre)
	f.refuse(f.lastSnapshot(pre))
	expect(t, tr.failures, 1, "failures")
	f.advance(10 * time.Second)
	f.alive(pre)
	f.advance(time.Second)
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.failures, 0, "failures after a plain completion")
}

// A lane that is late and on time again between two ticks, with its producer up the while,
// takes it down for the delay until the recovery completes.
func TestDelay_OnTimeAgainTakesAnUpProducerDown(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	expectDown(t, f, pre, false, "up")
	f.live(1, pre, lateBy)
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second)
	f.m.tick()
	tr := f.m.byID[pre]
	expect(t, tr.down, true, "down while the recovery is under way")
	expect(t, tr.cause, causeProcessingDelay, "cause")
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.down, false, "up once it completes")
}

// A recovery that ends without completing after part of its snapshot was delivered: what
// was generated before it ended is queued behind that, as behind a completed one, and sets
// no start either.
func TestDelay_MessagesQueuedBehindARecoveryThatFailedSetNoStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	queued := f.now()
	f.runWithAlives(time.Minute)
	f.processed(1, pre, queued, r.requestID) // part of its snapshot was delivered
	f.refuse(r)
	for range 5 {
		f.advance(time.Second)
		f.processed(1, pre, queued.Add(10*time.Second), 0)
	}
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.late, true, "late for the status")
	expect(t, l.lateSet, false, "no start")
}

// ---- where the late start is taken

// quietThenLate is a feed whose session finished the prematch producer up to the
// returned checkpoint, then had a quiet spell with only the SDK's own alives, and
// takes the next delivery just over the limit after it.
func quietThenLate(t *testing.T) (f *feed, finished time.Time, late func(taken Stamp)) {
	t.Helper()
	f = upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	finished = laneOf(f, 1, pre).checkpoint
	f.clock.advance(20500 * time.Millisecond) // no tick: nothing judged yet
	f.alive(pre)                              // the producer's clock offset is fresh
	at := finished.Add(100 * time.Millisecond)
	return f, finished, func(taken Stamp) { f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0) }
}

// The late start is what the session had finished before the delivery that proved the
// lateness: what the broker dropped between lies after it, and before the delivery.
func TestDelay_LateStartIsTheCheckpointBeforeTheFirstLateDelivery(t *testing.T) {
	f, finished, late := quietThenLate(t)
	late(f.stamp())
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "the delivery is late")
	expectTime(t, l.lateFrom, finished, "the start: before the delivery")
	expect(t, l.checkpoint.After(finished), true, "the delivery moved the checkpoint")
}

// An on-time alive taken after the late delivery, handled before it (the pump posts
// deliveries after they settle), makes the late one older than the newest sample; the
// start is recorded all the same.
func TestDelay_NewerOnTimeAliveDoesNotHideTheLateDelivery(t *testing.T) {
	f, finished, late := quietThenLate(t)
	taken := f.stamp()
	f.clock.advance(10 * time.Millisecond)
	f.alive(pre)
	f.m.sessionAlive(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), true, true) // held: a delivery has not settled
	late(taken)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "the late delivery is recorded")
	expectTime(t, l.lateFrom, finished, "its start")
}

// A delivery taken before a request went out, handled after it (the actor handles the
// essential facts first), was ahead of the snapshot: it counts.
func TestDelay_DeliveryTakenBeforeARequestCountsWhenHandledAfterIt(t *testing.T) {
	f, finished, late := quietThenLate(t)
	taken := f.stamp()
	f.clock.advance(10 * time.Millisecond)
	f.unsubscribed(pre) // a recovery of the producer goes out
	expect(t, f.m.byID[pre].active != nil, true, "a recovery in flight")
	late(taken)
	expect(t, laneOf(f, 1, pre).lateSet, true, "counted")
	expectTime(t, laneOf(f, 1, pre).lateFrom, finished, "its start")
	// one taken after the request went out is behind its snapshot
	g, _, glate := quietThenLate(t)
	g.clock.advance(10 * time.Millisecond)
	g.unsubscribed(pre)
	glate(g.stamp())
	expect(t, laneOf(g, 1, pre).lateSet, false, "not counted: behind the snapshot")
}

// A session that has seen its own snapshot_complete is behind no replay, though another
// session's keeps the recovery in flight: what it takes late, of what was generated
// after, counts.
func TestDelay_SessionPastItsOwnCompletionRecordsLatenessWhileAnotherReplays(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID) // session 2 still replays
	expect(t, f.m.byID[pre].active != nil, true, "in flight")
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	expect(t, laneOf(f, 1, pre).lateSet, true, "session 1 is late on what it took after its replay")
	f.live(2, pre, lateBy)
	expect(t, laneOf(f, 2, pre).lateSet, false, "session 2 is behind its own replay")
}

// ---- what counts as on time again

// With the producer's clock offset lapsed there is no age: not evidence of a lane on
// time. The start is kept, no gap opens, and nothing goes into the backlog.
func TestDelay_LapsedOffsetIsNotOnTimeAgain(t *testing.T) {
	f, from := lateLane(t)
	f.advance(25 * time.Second) // no alive: the offset lapses
	l := laneOf(f, 1, pre)
	expect(t, f.m.offsetFresh(f.m.byID[pre], f.m.mono()), false, "the offset has lapsed")
	expect(t, l.gap == nil, true, "no gap of the lane")
	expect(t, l.lateSet, true, "the start is kept")
	expectTime(t, l.lateFrom, from, "the same start")
	f.alive(pre)
	f.alive(live)
	f.live(1, pre, lateBy)
	f.advance(time.Second)
	expect(t, l.gap == nil, true, "still no gap, the lane is late")
}

// A producer's clock offset that lapsed while it is still alive: no age is no evidence the
// lane is on time. The producer stays down for the delay and nothing is asked, as the
// delay recovery would land in the backlog.
func TestDelay_LapsedOffsetKeepsTheProducerDownAndAsksNothing(t *testing.T) {
	f, from := lateLaneLong(t)
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second) // on time; no tick yet
	before := len(f.snapshots(pre))
	f.clock.advance(25 * time.Second)
	f.m.tick() // no alive for 25 s: the offset has lapsed, the producer is not silent
	tr := f.m.byID[pre]
	expect(t, f.m.offsetFresh(tr, f.m.mono()), false, "the offset has lapsed")
	expect(t, tr.inactive, false, "the producer is alive")
	expect(t, len(f.snapshots(pre)), before, "nothing asked")
	expect(t, tr.down, true, "down")
	expect(t, tr.cause, causeProcessingDelay, "for the delay")
	expectTime(t, laneOf(f, 1, pre).lateFrom, from, "the start is kept")
}

// lateLaneLong is lateLane with a maximum inactivity of 40 seconds, so that the clock
// offset lapses (after 20) before the producer is silent.
func lateLaneLong(t *testing.T) (*feed, time.Time) {
	t.Helper()
	f := withSettings(t, func(s *recoverySettings) { s.maxInactivity = 40 * time.Second })
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(60 * time.Second)
	f.live(1, pre, 45*time.Second)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "late")
	return f, l.lateFrom
}

// With the offset lapsed there is no age to say a delivery is late: a late message or a late
// alive records nothing.
func TestDelay_NoStartIsRecordedWithTheOffsetLapsed(t *testing.T) {
	for _, alive := range []bool{false, true} {
		f := withSettings(t, func(s *recoverySettings) { s.maxInactivity = 40 * time.Second })
		f.open(1, all)
		f.startFeed()
		f.bothUp(1)
		f.runWithAlives(60 * time.Second)
		f.clock.advance(25 * time.Second) // no alive: the offset has lapsed
		at := f.now().Add(-45 * time.Second)
		if alive {
			f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, false)
		} else {
			f.m.processed(sid(1), f.gen(1), pre, at, at, f.stamp(), 0)
		}
		expect(t, f.m.offsetFresh(f.m.byID[pre], f.m.mono()), false, "the offset has lapsed")
		expect(t, laneOf(f, 1, pre).lateSet, false, "nothing recorded without an age")
	}
}

// ---- a request that waits

// A gap opened by a lane on time again that waits for its backoff goes back into the late
// start when the lane turns late again, and the recovery is not sent into the backlog.
func TestDelay_WaitingGapGoesBackIntoTheLateStartWhenTheLaneIsLateAgain(t *testing.T) {
	f, from := lateLane(t)
	tr := f.m.byID[pre]
	tr.retryAt = f.m.mono() + 10*time.Second // the request waits for its backoff
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "an unasked gap of the lane's lateness")
	before := len(f.snapshots(pre))
	f.advance(time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, l.gap == nil, true, "the gap is taken back")
	expect(t, l.lateSet, true, "into the late start")
	expectTime(t, l.lateFrom, from, "the earliest start")
	lateFor(f, 12*time.Second) // the deadline passes, the lane stays late
	expect(t, len(f.snapshots(pre)), before, "no recovery into the backlog")
	expectDown(t, f, pre, true, "down for the delay")
	// the safety net is not held back: a late lane has no gap
	expect(t, f.m.hasGaps(tr), false, "no gap open")
	// on time again, it asks, from the earliest start
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "asked once on time")
	expectTime(t, f.lastSnapshot(pre).after, from, "from the late start")
}

// A gap that another reason joined is asked for as it is.
func TestDelay_GapJoinedByAnotherReasonIsNotTakenBack(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	tr.retryAt = f.m.mono() + 10*time.Second
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	l.gap = f.m.openGap(l.gap, f.now().Add(-time.Minute), false, causeChannelLost) // another reason's gap, joined
	f.advance(time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, l.gap != nil, true, "the joined gap stays")
}

// ---- a lost queue

// The queue is gone with its timing: a lost channel does not leave a quiet lane to be
// found late on a queue that is not bound, and the recovery after the loss is the only one.
func TestDelay_LostChannelLeavesNoQuietLaneToBeFoundLate(t *testing.T) {
	f, _ := lateLane(t)
	f.lost(1)
	f.live(1, pre, 0) // a straggler of the old queue, handled after the loss
	for second := 1; second <= 40; second++ {
		f.clock.advance(time.Second)
		if second%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	f.reopened(1)
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue that is gone")
	expect(t, f.lastSnapshot(pre).requestID, r.requestID, "no second recovery after the one of the loss")
}

// ---- a lane on time while another recovery of the producer is in flight

func TestDelay_LaneOnTimeWhileAnotherRecoveryIsInFlightKeepsItsGapAndAsksAgain(t *testing.T) {
	f, from := lateLane(t)
	tr := f.m.byID[pre]
	lateFor(f, 5*time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time while it is in flight
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.seq > tr.active.covers, true, "the gap is open and the recovery in flight does not cover it")
	before := len(f.snapshots(pre))
	f.snapshotComplete(1, pre, r.requestID)
	expect(t, l.gap != nil, true, "the gap survives the completion")
	expect(t, tr.failures, 0, "failures")
	expect(t, tr.down, true, "down: what the lateness may have dropped is not recovered yet")
	expect(t, len(f.snapshots(pre)), before+1, "a second recovery")
	expectTime(t, f.lastSnapshot(pre).after, from, "from the late start")
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.down, false, "up once it completes")
}

// The same for a queue lost with the connection, or replaced by a reset: what the lane
// took before is of the queue that is gone.
func TestDelay_LostConnectionLeavesNoQuietLaneToBeFoundLate(t *testing.T) {
	f, _ := lateLane(t)
	f.connectionDown()
	for second := 1; second <= 25; second++ {
		f.clock.advance(time.Second)
		if second%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	f.m.connectionUp()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue that is gone")
	expect(t, f.lastSnapshot(pre).requestID, r.requestID, "no second recovery after the one of the loss")
}

// ---- the delivery is an alive

// aliveLate is a session alive generated 100 ms after the lane's checkpoint and taken
// just over the limit after it, with the clock offset fresh, as quietThenLate's delivery.
func aliveLate(f *feed, finished time.Time, held bool) {
	at := finished.Add(100 * time.Millisecond)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, held)
}

// A lane whose only evidence is a session alive records the start at the checkpoint
// before that alive, and recovers from there once on time again.
func TestDelay_LateAliveRecordsTheStartBeforeItAndTheLaneRecoversFromThere(t *testing.T) {
	f, finished, _ := quietThenLate(t)
	aliveLate(f, finished, false)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "the alive is late")
	expectTime(t, l.lateFrom, finished, "the start: before the alive")
	expect(t, l.checkpoint.After(finished), true, "the alive moved the checkpoint")
	f.advance(10 * time.Millisecond)
	expect(t, l.late, true, "late for the status")
	before := len(f.snapshots(pre))
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "asked once on time")
	expectTime(t, f.lastSnapshot(pre).after, finished, "from the start before the alive")
}

// An alive held behind a delivery that has not settled moves no checkpoint, but a late
// one is as much evidence that the queue backed up: the start is the checkpoint, which
// the unsettled delivery keeps back.
func TestDelay_HeldLateAliveRecordsTheStartAndMovesNoCheckpoint(t *testing.T) {
	f, finished, _ := quietThenLate(t)
	aliveLate(f, finished, true)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "the held alive is late")
	expectTime(t, l.lateFrom, finished, "the start")
	expectTime(t, l.checkpoint, finished, "the checkpoint stays where the unsettled delivery keeps it")
}

// An alive generated before the last recovery of the producer ended was queued behind
// its replay: it records nothing.
func TestDelay_AliveGeneratedBeforeTheLastRecoveryEndedRecordsNothing(t *testing.T) {
	f, finished, _ := quietThenLate(t)
	f.unsubscribed(pre)
	f.complete(f.lastSnapshot(pre), 1)
	aliveLate(f, finished, false) // generated before the recovery completed
	expect(t, laneOf(f, 1, pre).lateSet, false, "queued behind the replay")
}

// ---- the terms of the conditions

// With the offset lapsed again before the tick, an on-time sample is no evidence either.
func TestDelay_OnTimeSampleWithTheOffsetLapsedBeforeTheTickIsNoEvidence(t *testing.T) {
	f, from := lateLane(t)
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second) // on time; no tick yet
	f.clock.advance(25 * time.Second)
	f.m.tick() // no alive since: the offset has lapsed
	l := laneOf(f, 1, pre)
	expect(t, f.m.offsetFresh(f.m.byID[pre], f.m.mono()), false, "the offset has lapsed")
	expect(t, l.gap == nil, true, "no gap")
	expectTime(t, l.lateFrom, from, "the start is kept")
}

// A lane with no age at all (its timing was forgotten) is not on time by that.
func TestDelay_LaneWithNoAgeIsNotOnTimeAgain(t *testing.T) {
	f, from := lateLane(t)
	l := laneOf(f, 1, pre)
	l.hasAge, l.age, l.taken = false, time.Second, false
	before := len(f.snapshots(pre))
	f.advance(time.Second)
	expect(t, l.gap == nil, true, "no gap")
	expect(t, len(f.snapshots(pre)), before, "nothing asked")
	expect(t, f.m.byID[pre].down, true, "down")
	expect(t, f.m.byID[pre].cause, causeProcessingDelay, "for the delay")
	expectTime(t, l.lateFrom, from, "the start is kept")
}

// Once the feed is closed nothing opens either.
func TestDelay_ClosedFeedOpensNoGap(t *testing.T) {
	f, _ := lateLane(t)
	f.m.close()
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).gap == nil, true, "no gap")
}

// A reset under way: what the session handles from the queue being replaced is no
// quiet spell of the new one.
func TestDelay_QuietLaneWhileAResetIsUnderWayRecordsNothing(t *testing.T) {
	f, _ := upWithAliveTaken(t)
	f.m.session(sid(1)).underway = 1
	for second := 1; second <= 25; second++ {
		f.clock.advance(time.Second)
		if second%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue being replaced")
}

// upWithAliveTaken is a feed whose session took a live message just now.
func upWithAliveTaken(t *testing.T) (*feed, time.Time) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	return f, laneOf(f, 1, pre).checkpoint
}

// A session past its own snapshot_complete that takes nothing is a quiet lane, though
// another session's replay keeps the recovery in flight; the other session is not.
func TestDelay_QuietSessionPastItsOwnCompletionRecordsTheStartWhileAnotherReplays(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	for second := 1; second <= 25; second++ {
		f.clock.advance(time.Second)
		if second%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	expect(t, f.m.byID[pre].active != nil, true, "still in flight")
	expect(t, laneOf(f, 1, pre).lateSet, true, "the session past its completion is quiet")
	expect(t, laneOf(f, 2, pre).lateSet, false, "the session that replays is not")
}

// ---- evidence belongs to the lane's current queue

// lateDeliveryTakenBefore returns a late delivery the session took now, not yet handled,
// on a lane that is already late from the returned start.
func lateDeliveryTakenBefore(t *testing.T) (f *feed, from time.Time, handle func()) {
	t.Helper()
	f, from = lateLane(t)
	lateFor(f, 40*time.Second)
	taken, gen := f.stamp(), f.gen(1)
	at := f.now().Add(-lateBy)
	return f, from, func() { f.m.processed(sid(1), gen, pre, at, at, taken, 0) }
}

// A late delivery of a queue that was lost, handled while the channel is lost, or after it
// was bound again, records nothing: the loss recovery keeps the start, and the replacement
// queue's on-time sample asks for nothing more.
func TestDelay_LateDeliveryOfALostQueueRecordsNothing(t *testing.T) {
	for _, afterRebind := range []bool{false, true} {
		f, from, handle := lateDeliveryTakenBefore(t)
		f.clock.advance(10 * time.Millisecond)
		f.lost(1)
		if !afterRebind {
			handle()
			expect(t, laneOf(f, 1, pre).lateSet, false, "handled while lost")
		}
		f.reopened(1)
		r := f.lastSnapshot(pre)
		expectTime(t, r.after, from, "the loss recovery starts at the original start")
		if afterRebind {
			handle()
		}
		expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue that is gone")
		f.complete(r, 1)
		f.runWithAlives(2 * time.Second)
		f.live(1, pre, time.Second)
		f.advance(10 * time.Millisecond)
		expect(t, f.lastSnapshot(pre).requestID, r.requestID, "no second recovery")
		expectDown(t, f, pre, false, "up")
	}
}

// A newer on-time alive handled before an older delivery leaves the lane's last take where
// it was: the older delivery does not make it look quiet.
func TestDelay_OlderSettlementDoesNotMakeALaneLookQuiet(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	older := f.stamp()
	f.clock.advance(15 * time.Second)
	f.alive(pre)
	f.sessionAlive(1, pre)
	newer := f.m.session(sid(1)).lane(pre).lastAt
	f.clock.advance(6 * time.Second)
	f.alive(pre)
	at := f.now().Add(-21 * time.Second)
	f.m.processed(sid(1), f.gen(1), pre, at, at, older, 0) // settled late: taken 21 s ago, on time then
	expect(t, laneOf(f, 1, pre).lastAt, newer, "the last take stays")
	f.m.tick()
	expect(t, laneOf(f, 1, pre).lateSet, false, "not quiet")
}

// ---- the replay boundary outlives the request

// A late delivery taken before an unrelated recovery was asked for, handled after it has
// completed (which moved the checkpoint), starts where the session had finished before.
func TestDelay_DeliveryTakenBeforeARequestStartsBeforeTheCheckpointItsCompletionMoved(t *testing.T) {
	f, finished, late := quietThenLate(t)
	taken := f.stamp()
	f.clock.advance(10 * time.Millisecond)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	expect(t, laneOf(f, 1, pre).checkpoint.After(finished), true, "the completion moved the checkpoint")
	late(taken)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "counted")
	expectTime(t, l.lateFrom, finished, "from before the late delivery")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expectTime(t, f.lastSnapshot(pre).after, finished, "the follow-up starts there")
}

// A completed subscription is behind no replay after its own completion, but what it took
// while the replay was on its way, or that was generated before it ended, is.
func TestDelay_CompletedSubscriptionRejectsWhatWasBehindItsReplay(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.runWithAlives(25 * time.Second)
	f.live(1, pre, 22*time.Second) // generated after the request, taken before its own completion
	expect(t, laneOf(f, 1, pre).lateSet, false, "behind its replay")
	f.snapshotComplete(1, pre, r.requestID)
	f.live(1, pre, 22*time.Second) // taken after, generated before it ended
	expect(t, laneOf(f, 1, pre).lateSet, false, "generated before its replay ended")
	f.runWithAlives(25 * time.Second)
	f.live(1, pre, 22*time.Second) // generated after it
	expect(t, laneOf(f, 1, pre).lateSet, true, "after")
}

// The recovery's claim on a gap that only the lateness opened: a subscription late again
// after its own completion does not retract it while a sibling still replays, and the
// recovery sent for it holds the next one back.
func TestDelay_ActiveRecoveryKeepsItsClaimOnADelayGap(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	r := f.lastSnapshot(pre)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "a gap of the lateness")
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.runWithAlives(25 * time.Second)
	f.live(1, pre, 22*time.Second) // late again, the sibling still replays
	expect(t, l.lateSet, true, "late again")
	expect(t, l.gap != nil, true, "the gap stays covered")
	f.snapshotComplete(2, pre, r.requestID)
	expect(t, l.gap == nil, true, "closed by the completion")
	expect(t, f.m.byID[pre].delayNotBefore > f.m.mono(), true, "the recovery of the delay gap was sent a minute ago at most")
}

// ---- silence is not undone by an older measure

// A lane found quiet keeps the age of its last on-time sample; a message of an event
// recovery that arrives updates its last take but not its age: no evidence it is on time.
func TestDelay_SnapshotMessageIsNotEvidenceThatAQuietLaneIsOnTime(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	for second := 1; second <= 25; second++ {
		f.clock.advance(time.Second)
		if second%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "quiet")
	before := len(f.snapshots(pre))
	f.m.processed(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), 77) // a snapshot message of an event recovery
	f.alive(pre)
	f.advance(time.Second)
	expect(t, l.gap == nil, true, "no gap")
	expect(t, l.lateSet, true, "the start is kept")
	expect(t, len(f.snapshots(pre)), before, "nothing asked")
	f.live(1, pre, time.Second) // an on-time delivery is
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "asked once a delivery is on time")
}

// The same for a queue lost with the connection, or replaced by a reset, as for a lost
// channel: a late delivery of the queue that is gone, handled after, records nothing.
func TestDelay_LateDeliveryOfAQueueLostWithTheConnectionRecordsNothing(t *testing.T) {
	f, _, handle := lateDeliveryTakenBefore(t)
	f.clock.advance(10 * time.Millisecond)
	f.connectionDown()
	handle()
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue that is gone")
}

// A delivery taken while the channel was lost, handled after it was bound again, is of the
// queue that is gone too.
func TestDelay_LateDeliveryTakenWhileTheChannelWasLostRecordsNothing(t *testing.T) {
	f, _ := lateLane(t)
	lateFor(f, 40*time.Second)
	f.lost(1)
	f.clock.advance(10 * time.Millisecond)
	taken, gen := f.stamp(), f.gen(1) // the queue that is lost is the one it was taken from
	at := f.now().Add(-lateBy)
	f.clock.advance(10 * time.Millisecond)
	f.reopened(1)
	f.m.processed(sid(1), gen, pre, at, at, taken, 0)
	expect(t, laneOf(f, 1, pre).lateSet, false, "taken before the new queue began")
}

// An older alive handled after a newer one leaves the last take where it was.
func TestDelay_OlderAliveDoesNotMakeALaneLookQuiet(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	older := f.stamp()
	f.clock.advance(15 * time.Second)
	f.alive(pre)
	f.sessionAlive(1, pre)
	newer := laneOf(f, 1, pre).lastAt
	f.clock.advance(6 * time.Second)
	at := f.now().Add(-21 * time.Second)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, older, true, false)
	expect(t, laneOf(f, 1, pre).lastAt, newer, "the last take stays")
}

// What was generated before the replay before ended is behind it, though the delivery was
// taken before the next request went out and handled after it completed.
func TestDelay_DeliveryBehindTheReplayBeforeCountsNothingWhenHandledAfterTheNextRequest(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	f.complete(f.lastSnapshot(pre), 1) // the replay ends here, for the session
	f.runWithAlives(40 * time.Second)
	taken := f.stamp()
	at := f.now().Add(-45 * time.Second) // generated before that replay ended
	f.clock.advance(10 * time.Millisecond)
	f.unsubscribed(pre)
	f.complete(f.lastSnapshot(pre), 1)
	f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
	expect(t, laneOf(f, 1, pre).lateSet, false, "queued behind the replay before")
}

// A recovery that ends without completing ends its replay for the sessions: what is
// generated after counts.
func TestDelay_ReplayOfAFailedRecoveryEnds(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	f.refuse(f.lastSnapshot(pre))
	f.m.byID[pre].retryAt = f.m.mono() + time.Hour // no second request meanwhile
	f.runWithAlives(25 * time.Second)
	f.live(1, pre, 22*time.Second)
	expect(t, laneOf(f, 1, pre).lateSet, true, "generated after it ended")
}

// ---- the producer is not up while a lane keeps a late start

// A late delivery sets the lane's late start between two ticks, while the producer's
// delay flag still holds what the last tick found: a recovery of another reason that
// completes then does not bring the producer up. It stays down for the processing
// delay until the lane is on time again and what it may have missed is recovered.
func TestDelay_CompletionBetweenTicksKeepsTheProducerDownForALateStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	tr := f.m.byID[pre]
	f.live(1, pre, lateBy) // no tick since: the delay flag is still false
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	expect(t, laneOf(f, 1, pre).lateSet, true, "the lane keeps a late start")
	expect(t, tr.delayed, false, "the last tick found no delay")
	f.snapshotComplete(1, pre, r.requestID)
	expect(t, tr.down, true, "a completion does not bring it up")
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "it is down for the delay")
	f.advance(10 * time.Millisecond)
	expect(t, tr.down, true, "and stays down at the tick")
	// the lane is on time again: it asks from its late start, and the producer is up when that completes
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, f.lastSnapshot(pre).requestID != r.requestID, true, "asked for what the lateness may have dropped")
	expect(t, tr.down, true, "down until it completes")
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.down, false, "up")
}

// The same when the clock offset lapses: the delay flag is false because no age can be
// judged, and the late start is still there when a recovery completes.
func TestDelay_CompletionWithALapsedOffsetKeepsTheProducerDownForALateStart(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(45 * time.Second) // no alive: the offset lapses and the producer goes silent
	expect(t, tr.delayed, false, "no age can be judged")
	expect(t, laneOf(f, 1, pre).lateSet, true, "the late start is kept")
	f.alive(pre) // the producer is back; its gap is asked for
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	expect(t, laneOf(f, 1, pre).lateSet, true, "the lane has given no evidence since")
	expect(t, tr.down, true, "not up")
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "down for the delay")
}

// ---- helpers

// quietFor moves the clock second by second with an alive of both producers every ten
// seconds, in the queues of these sessions only: the others take nothing.
func quietFor(f *feed, d time.Duration, sessions ...int) {
	for range int(d / time.Second) {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			for _, p := range []int{preProducer, liveProducer} {
				f.alive(p)
				for _, n := range sessions {
					f.sessionAlive(n, p)
				}
			}
		}
		f.m.tick()
	}
}

// ---- where a lost queue's gap starts

// A late lane that loses its queue (a lost channel, or a reset) opens its gap at the late
// start, and remembers it as where the loss began: a seed the client sets afterwards,
// later than that point, moves neither the gap nor the recovery after it.
func TestDelay_LostQueueOfALateLaneKeepsTheLateStartThroughAReseed(t *testing.T) {
	for _, how := range []string{"channel lost", "reset"} {
		t.Run(how, func(t *testing.T) {
			f := newFeed(t)
			f.cat.from[pre] = f.now().Add(-time.Hour)
			f.open(1, all)
			f.startFeed()
			f.clock.advance(10 * time.Minute)
			f.live(1, pre, 0)
			l := laneOf(f, 1, pre)
			late := l.checkpoint
			l.lateSet, l.lateFrom = true, late // found late there, as the next delivery would
			f.clock.advance(10 * time.Minute)
			f.live(1, pre, 0)
			expect(t, l.checkpoint.After(late), true, "the checkpoint moved on")
			switch how {
			case "channel lost":
				f.lost(1)
			default:
				f.m.session(sid(1)).underway = 1
				f.resetDoneOf(sid(1), 1, true)
			}
			expect(t, l.hasLoss, true, "the loss is remembered")
			f.m.rewind(pre, late.Add(5*time.Minute)) // a later seed, between the two
			expectTime(t, l.gap.from, late, "the gap starts where the loss began, at the late start")
			if how == "channel lost" {
				f.reopened(1)
			}
			f.alive(pre)
			expectTime(t, f.lastSnapshot(pre).after, late, "the recovery starts there")
		})
	}
}

// ---- the net and a late lane's start

// A late lane whose late start lies within the margin of the recovery window's edge, though
// its checkpoint is well inside the window, is not reset: a recovery from its start could
// not be repeated after the reset. The checkpoint alone would have allowed it.
func TestNet_LateStartInsideTheMarginOfTheWindowEdgeIsNotResetAndTheSessionLags(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	l := f.m.session(sid(1)).lane(pre)
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	edge, _ := f.m.windowStart(f.m.byID[pre])
	l.lateSet, l.lateFrom = true, pn.Add(-55*time.Minute)
	if !l.lateFrom.Before(edge.Add(resetWindowMargin)) || !l.checkpoint.After(edge.Add(resetWindowMargin+5*time.Minute)) {
		t.Fatalf("the late start %v must lie inside the margin of the window's edge %v and the checkpoint %v well outside it", l.lateFrom, edge, l.checkpoint)
	}
	before := f.calls()
	expect(t, f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)), -1, "a request")
	expect(t, f.calls(), before, "requests")
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.lagging(1), true, "the session lags")
	expect(t, f.logCount(notResetOutsideWindow), 1, "warnings of the net not resetting it")
}

// The same lane with its late start well inside the window is reset as before.
func TestNet_LateStartWellInsideTheWindowIsResetAsBefore(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	l := f.m.session(sid(1)).lane(pre)
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	l.lateSet, l.lateFrom = true, pn.Add(-30*time.Minute)
	before := f.calls()
	f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before))
	f.accept(f.lastSnapshot(pre))
	f.accept(f.lastSnapshot(live))
	expectSessions(t, f.resetSessions(), []int{1}, "resets")
	expect(t, f.lagging(1), false, "the session lags")
	expect(t, f.logCount(notResetOutsideWindow), 0, "warnings of a reset not made")
}

// ---- the order of the facts is not the order of the deliveries

// The consuming goroutine and the actor are two. Each delivery carries the generation of the
// queue it was taken from, and a snapshot_complete the stamp it was taken at, so the machine
// judges a delivery by its own queue and a replay by when it ended for the session, whatever
// order the facts are handled in. These tests post them in the wrong order, with their true
// generations and stamps.

// A late delivery of the replacement queue, handled before the fact that announces the queue,
// is evidence of that queue: it records the late start, which the announcement does not take
// away, and the recoveries bring the producer up.
func TestDelay_DeliveryOfTheNewQueueHandledBeforeItsAnnouncementIsEvidence(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	next := f.gen(1) + 1
	f.lost(1)
	f.advance(10 * time.Millisecond)
	generated := f.now().Add(-lateBy)
	f.m.processed(sid(1), next, pre, generated, generated, f.stamp(), 0) // taken on the new queue
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "a late start of the new queue")
	f.advance(10 * time.Millisecond)
	f.reopened(1) // the announcement, handled after
	expect(t, l.lateSet, true, "the announcement keeps it")
	r := f.lastSnapshot(pre)
	expect(t, f.inFlight(pre), r.requestID, "the recovery of the loss is asked for")
	f.complete(r, 1)
	expect(t, tr.down, true, "down: the late start is not recovered")
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time again
	f.advance(10 * time.Millisecond)
	second := f.lastSnapshot(pre)
	expect(t, second.requestID != r.requestID, true, "one more recovery, of what the lateness may have dropped")
	f.complete(second, 1)
	f.advance(10 * time.Millisecond)
	expect(t, tr.down, false, "up")
	expect(t, f.m.hasGaps(tr) || tr.active != nil || f.m.anyLateStart(tr), false, "nothing is left")
}

// A late delivery of the replacement queue handled before the loss of the old one is, and
// not only before its announcement, is evidence too, and the loss does not take it away.
func TestDelay_DeliveryOfTheNewQueueHandledBeforeTheLossOfTheOldIsKept(t *testing.T) {
	f, _ := lateLane(t)
	next := f.gen(1) + 1
	generated := f.now().Add(-lateBy)
	l := laneOf(f, 1, pre)
	f.advance(10 * time.Millisecond)
	f.m.processed(sid(1), next, pre, generated, generated, f.stamp(), 0)
	expect(t, l.evGen, next, "evidence of the new queue")
	f.lost(1)
	expect(t, l.lateSet, true, "the loss of the old queue keeps it")
	expect(t, l.taken, true, "and the take")
}

// While a reset is under way the queue the machine knows is the one being replaced: a
// delivery of it is no evidence, one of a later generation is that of the replacement, also
// when it is handled before the reset is reported done; after it, only the old one is not.
func TestDelay_DeliveriesWhileAResetIsUnderWayAreJudgedByTheirQueue(t *testing.T) {
	f, _ := upWithAliveTaken(t)
	l := laneOf(f, 1, pre)
	old := f.gen(1)
	f.m.session(sid(1)).underway = 1
	lastAt := l.lastAt
	f.advance(10 * time.Millisecond)
	f.m.processed(sid(1), old, pre, f.now(), f.now(), f.stamp(), 0)
	expect(t, l.lastAt, lastAt, "the queue being replaced is no evidence")
	f.advance(10 * time.Millisecond)
	f.m.processed(sid(1), old+1, pre, f.now(), f.now(), f.stamp(), 0)
	expect(t, l.lastAt > lastAt, true, "the replacement is, handled before the reset is done")
	f.resetDoneOf(sid(1), 1, true)
	lastAt = l.lastAt
	f.advance(10 * time.Millisecond)
	f.m.processed(sid(1), old, pre, f.now(), f.now(), f.stamp(), 0)
	expect(t, l.lastAt, lastAt, "the old queue stays gone once the reset is done")
	f.m.processed(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), 0)
	expect(t, l.lastAt > lastAt, true, "the new one is evidence")

	// the next reset replaces the queue the last one bound
	bound := f.gen(1)
	f.m.session(sid(1)).underway = 2
	lastAt = l.lastAt
	f.advance(10 * time.Millisecond)
	f.m.processed(sid(1), bound, pre, f.now(), f.now(), f.stamp(), 0)
	expect(t, l.lastAt, lastAt, "the queue the last reset bound is the one being replaced")
	f.m.processed(sid(1), bound+1, pre, f.now(), f.now(), f.stamp(), 0)
	expect(t, l.lastAt > lastAt, true, "its replacement is evidence")
}

// A late delivery of the queue that was lost, handled after the replacement is announced, is
// not evidence of the new one, taken before the announcement was handled or after.
func TestDelay_DeliveryOfTheOldQueueHandledAfterTheRebindIsNotEvidence(t *testing.T) {
	for _, takenAfter := range []bool{false, true} {
		f, _ := lateLane(t)
		old := f.gen(1)
		taken := f.stamp()
		generated := f.now().Add(-lateBy)
		f.advance(10 * time.Millisecond)
		f.lost(1)
		f.reopened(1)
		if takenAfter {
			f.advance(10 * time.Millisecond)
			taken = f.stamp() // the stamp alone would say the new queue
		}
		f.m.processed(sid(1), old, pre, generated, generated, taken, 0)
		l := laneOf(f, 1, pre)
		expect(t, l.lateSet, false, fmt.Sprintf("no start from a queue that is gone (taken after the rebind: %v)", takenAfter))
		expect(t, l.taken, false, "no take")
		expect(t, l.hasAge, false, "no age")
	}
}

// A live message taken after the consumer saw snapshot_complete, and handled after the
// actor did however late, is not behind the replay: it records the late start. One taken before
// the marker is, and records nothing.
func TestDelay_LiveMessageTakenAfterTheMarkerIsAfterTheReplay(t *testing.T) {
	for _, afterMarker := range []bool{true, false} {
		f := upWith(t, all)
		quietFor(f, 30*time.Second)
		tr := f.m.byID[pre]
		f.unsubscribed(pre)
		r := f.lastSnapshot(pre)
		f.accept(r)
		quietFor(f, 5*time.Second)
		marker := f.stamp() // the consumer takes snapshot_complete
		var generated time.Time
		if afterMarker {
			f.advance(time.Second)
			generated = f.now() // sent after the replay ended
		} else {
			generated = f.now().Add(-time.Second) // queued ahead of the marker
		}
		quietFor(f, 25*time.Second)
		taken := f.stamp()
		f.m.snapshotComplete(sid(1), pre, r.requestID, marker) // the actor handles it now
		f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0)
		l := laneOf(f, 1, pre)
		expect(t, l.lateSet, afterMarker, fmt.Sprintf("a late start (taken after the marker: %v)", afterMarker))
		f.advance(time.Second)
		f.live(1, pre, time.Second)
		f.advance(10 * time.Millisecond)
		if afterMarker {
			// the late start is recovered once the lane is on time
			second := f.lastSnapshot(pre)
			expect(t, second.requestID != r.requestID, true, "a recovery of what the lateness may have dropped")
			f.complete(second, 1)
			f.advance(10 * time.Millisecond)
		}
		expect(t, tr.down, false, "up")
		expect(t, f.m.hasGaps(tr) || tr.active != nil || f.m.anyLateStart(tr), false, "nothing is left")
	}
}

// The replay of an event recovery ends for the session at the stamp of its marker too.
func TestDelay_LiveMessageTakenAfterTheMarkerOfAnEventRecoveryIsAfterItsReplay(t *testing.T) {
	f := upWith(t, all)
	quietFor(f, 30*time.Second)
	id := f.recoverEvent(pre)
	f.acceptEvent(id)
	quietFor(f, 5*time.Second)
	marker := f.stamp()
	f.advance(time.Second)
	generated := f.now()
	quietFor(f, 25*time.Second)
	taken := f.stamp()
	f.m.snapshotComplete(sid(1), pre, id, marker) // the actor handles it now
	f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0)
	expect(t, laneOf(f, 1, pre).lateSet, true, "a late start: the message is after the replay")
}

// ---- a replay delays the whole queue

// A session's queue is one for every producer it receives: the replay of a recovery of one
// producer delays the live messages of the other, which are old when handled and say
// nothing of loss.

// lateOtherProducer is what a session of two producers takes of the prematch one while a
// replay of the live one, started by start, is on its way and after it ended: late
// messages generated before its end set no late start and ask for no recovery; one
// generated after it does.
func lateOtherProducer(t *testing.T, start func(f *feed) (end func())) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	tr := f.m.byID[pre]
	end := start(f)
	f.live(1, pre, lateBy) // queued behind the replay of the other producer
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, tr.delayed, true, "the status is judged as before: the lane is late")
	expect(t, l.lateSet, false, "no start: it was behind the replay")
	end()
	f.live(1, pre, lateBy) // generated before the end, handled after it
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet, false, "no start: generated before the replay ended")
	before := len(f.snapshots(pre))
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, lateBy) // generated after the end
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet, true, "a start for what is generated after it")
	expect(t, len(f.snapshots(pre)), before, "no recovery of the producer meanwhile")
}

func TestDelay_ReplayOfAnotherProducerOnTheQueueSetsNoStart(t *testing.T) {
	lateOtherProducer(t, func(f *feed) func() {
		f.unsubscribed(live)
		r := f.lastSnapshot(live)
		f.accept(r)
		return func() { f.snapshotComplete(1, live, r.requestID) }
	})
}

func TestDelay_EventRecoveryOnTheQueueSetsNoStart(t *testing.T) {
	lateOtherProducer(t, func(f *feed) func() {
		id := f.recoverEvent(live)
		f.m.answered(id, nil)
		return func() { f.snapshotComplete(1, live, id) }
	})
}

// Two replays that overlap are one episode: what was generated before the last one ended
// is behind it, though the first has ended.
func TestDelay_OverlappingReplaysEndWithTheLastOne(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	id := f.recoverEvent(pre)
	f.m.answered(id, nil)
	f.snapshotComplete(1, live, r.requestID) // the first ends, the event's replay is still on its way
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, lateBy) // generated after the first ended
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "behind the replay still on its way")
	f.snapshotComplete(1, pre, id)
	f.live(1, pre, lateBy)
	expect(t, l.lateSet, false, "generated before the last one ended")
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, lateBy)
	expect(t, l.lateSet, true, "generated after it")
}

// ---- a waiting delay gap and a lane seen late

// A gap that only a lane's lateness opened, and nothing has asked for, goes back into the
// late start whenever the lane is seen late, though the message that shows it was queued
// behind a replay and may not set a new start: the recovery that is in flight completes
// and sends nothing for it into the backlog.
func TestDelay_WaitingDelayGapGoesBackWhenTheLaneIsSeenLateBehindAReplay(t *testing.T) {
	f, from := lateLane(t)
	lateFor(f, 30*time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time while it is in flight: the gap opens and waits
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "a delay gap waits behind the recovery in flight")
	f.advance(time.Second)
	f.live(1, pre, lateBy) // queued behind that replay
	f.advance(10 * time.Millisecond)
	expect(t, l.late, true, "seen late")
	expect(t, l.gap == nil, true, "the gap is taken back")
	expect(t, l.lateSet, true, "into the late start")
	expectTime(t, l.lateFrom, from, "the earlier start")
	before := len(f.snapshots(pre))
	f.snapshotComplete(1, pre, r.requestID)
	expect(t, len(f.snapshots(pre)), before, "nothing is sent into the backlog")
	expectDown(t, f, pre, true, "down for the delay")
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "asked once on time, on evidence")
	expectTime(t, f.lastSnapshot(pre).after, from, "from the late start")
}

// The same before any tick: the completion is handled right after the late message.
func TestDelay_WaitingDelayGapGoesBackAtTheSampleBeforeATick(t *testing.T) {
	f, _ := lateLane(t)
	lateFor(f, 30*time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, lateBy)
	before := len(f.snapshots(pre))
	f.snapshotComplete(1, pre, r.requestID)
	expect(t, len(f.snapshots(pre)), before, "nothing is sent into the backlog")
	expect(t, laneOf(f, 1, pre).lateSet, true, "kept in the late start")
}

// A lane that takes nothing while a replay is on its way is late for the status, and a
// waiting delay gap goes back too, though no message shows it.
func TestDelay_WaitingDelayGapGoesBackWhenTheLaneIsQuietBehindAReplay(t *testing.T) {
	f, _ := lateLane(t)
	lateFor(f, 30*time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "a delay gap waits")
	quietFor(f, 25*time.Second)
	expect(t, l.late, true, "quiet: late for the status")
	expect(t, l.gap == nil && l.lateSet, true, "the gap is taken back")
}

// ---- a delay loss and a reseed

// A lane that is on time again before the producer's first recovery completed has its
// late start in the gap; a start the client sets later than that point moves the seed
// and not what the lateness may have dropped, as for a lost queue.
func TestDelay_LateStartOfALaneOnTimeAgainSurvivesAReseed(t *testing.T) {
	f := newFeed(t)
	f.cat.from[pre] = f.now().Add(-time.Hour)
	f.open(1, all)
	f.startFeed()
	f.clock.advance(10 * time.Minute)
	f.live(1, pre, 0)
	l := laneOf(f, 1, pre)
	late := l.checkpoint
	l.lateSet, l.lateFrom, l.lateAt = true, late, f.m.mono() // found late there, as the next delivery would
	f.m.byID[pre].retryAt = f.m.mono() + time.Hour           // the first request waits
	f.clock.advance(10 * time.Minute)
	f.alive(pre)
	f.live(1, pre, time.Second) // on time again
	f.advance(10 * time.Millisecond)
	expect(t, l.gap != nil && l.gap.fromLate, true, "the delay gap is open, with the seed gap")
	expect(t, l.lateSet, false, "the start is used")
	f.m.rewind(pre, late.Add(5*time.Minute)) // a later seed
	expectTime(t, l.gap.from, late, "the gap still starts where the lateness began")
	f.m.byID[pre].retryAt = 0
	f.advance(time.Second)
	expectTime(t, f.lastSnapshot(pre).after, late, "and so does the first recovery")
}

// ---- why a recovery starts before the checkpoint

// A start older than the session's checkpoint that its own late start does not account
// for (the producer's alive gap here) is named neutrally.
func TestDelay_RecoveryStartedByAnotherGapIsNotBlamedOnTheLateStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	for range 25 { // the producer's alives stop, the session's messages flow
		f.clock.advance(time.Second)
		f.live(1, pre, 0)
		f.m.tick()
	}
	expect(t, f.m.byID[pre].inactive, true, "the producer went silent")
	f.alive(pre)
	a := f.m.byID[pre].active
	expect(t, a != nil, true, "a recovery")
	why, ok := a.earlier[sid(1)]
	expect(t, ok, true, "it starts before the checkpoint")
	expect(t, why, "an earlier gap of the producer", "why")
	expect(t, laneOf(f, 1, pre).lateSet, false, "the lane has no late start")
}

// A late alive of the session taken on a queue that is lost or replaced before it is
// handled records nothing: no late start, no take, no age.
func TestDelay_LateSessionAliveOfALostQueueRecordsNothing(t *testing.T) {
	for _, how := range []string{"lost", "reset"} {
		t.Run(how, func(t *testing.T) {
			f := upWith(t, all)
			f.runWithAlives(30 * time.Second)
			l := laneOf(f, 1, pre)
			taken, gen := f.stamp(), f.gen(1)
			generated := f.now().Add(-lateBy)
			lastAt := l.lastAt
			f.advance(time.Second)
			if how == "lost" {
				f.lost(1)
				f.reopened(1)
			} else {
				f.m.session(sid(1)).underway = 1
				f.resetDoneOf(sid(1), 1, true)
			}
			f.m.sessionAlive(sid(1), gen, pre, generated, generated, taken, true, false)
			expect(t, l.lateSet, false, "no late start")
			expect(t, l.lastAt, lastAt, "no take")
			expect(t, l.hasAge, false, "no age of the new queue")
		})
	}
}

// ---- at most one delay recovery a minute

// delayCycle is a lane that was late, on time again and recovered, then late again after
// the replay of that recovery: it keeps a late start, and the next recovery of what the
// lateness may have dropped is held back for a minute from the last one sent.
func delayCycle(t *testing.T) *feed {
	t.Helper()
	f, _ := lateLane(t)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	quietFor(f, lateBy+time.Second, 1)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).lateSet, true, "late again")
	return f
}

// A lane on time again within a minute of the last delay recovery asks nothing, keeps
// where it was late from, and the producer stays down for the processing delay; it asks
// once the minute has passed.
func TestDelay_OnTimeAgainWithinAMinuteOfTheLastDelayRecoveryWaitsForTheMinute(t *testing.T) {
	f := delayCycle(t)
	tr := f.m.byID[pre]
	l := laneOf(f, 1, pre)
	from := l.lateFrom
	before := len(f.snapshots(pre))
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before, "nothing asked inside the minute")
	expect(t, l.lateSet && l.gap == nil, true, "the start is kept, no gap is held open")
	expectDown(t, f, pre, true, "down")
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "for the processing delay")
	until := tr.delayNotBefore
	for f.m.mono() < until {
		quietFor(f, time.Second, 1)
		f.live(1, pre, time.Second)
		if f.m.mono() < until {
			expect(t, len(f.snapshots(pre)), before, "still nothing")
		}
	}
	f.advance(time.Second)
	expect(t, len(f.snapshots(pre)), before+1, "asked once the minute has passed")
	expectTime(t, f.lastSnapshot(pre).after, from, "from the late start")
}

// A recovery for another reason inside the minute goes out as today, and covers the
// late start of a lane that is on time.
func TestDelay_RecoveryForAnotherReasonInsideTheMinuteCoversTheLateStart(t *testing.T) {
	f := delayCycle(t)
	tr := f.m.byID[pre]
	from := laneOf(f, 1, pre).lateFrom
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	before := len(f.snapshots(pre))
	f.unsubscribed(pre)
	expect(t, len(f.snapshots(pre)), before+1, "it goes out")
	r := f.lastSnapshot(pre)
	expectTime(t, r.after, from, "from the late start, which it covers")
	f.complete(r, 1)
	expect(t, laneOf(f, 1, pre).lateSet, false, "nothing is left of the late start")
	expect(t, tr.down, false, "up")
	expect(t, len(f.snapshots(pre)), before+1, "no second recovery")
}

// The first delay recovery after a quiet period goes out at once.
func TestDelay_FirstDelayRecoveryAfterAQuietPeriodGoesOutAtOnce(t *testing.T) {
	f, _ := lateLane(t)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	f.runWithAlives(90 * time.Second) // on time throughout
	before := len(f.snapshots(pre))
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "asked at once")
}

// A consumer that flaps for ten minutes gets at most one delay recovery a minute, is
// never down as "recovery failed" for it, and is down for the processing delay for as
// long as a lane keeps a late start.
func TestDelay_FlappingConsumerGetsOneDelayRecoveryAMinute(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	started := f.m.mono()
	var sentAt []time.Duration
	for step := range 600 {
		f.clock.advance(time.Second)
		if step%10 == 9 {
			f.alive(pre)
			f.alive(live)
		}
		if step%12 < 6 {
			f.live(1, pre, lateBy)
		} else {
			f.live(1, pre, time.Second)
		}
		f.m.tick()
		if tr.active != nil {
			sentAt = append(sentAt, tr.active.issuedMono)
			f.complete(f.lastSnapshot(pre), 1)
		}
		if f.m.anyLateStart(tr) {
			expect(t, tr.down, true, "down while a lane keeps a late start")
		}
	}
	for i := 1; i < len(sentAt); i++ {
		expect(t, sentAt[i]-sentAt[i-1] >= delayRecoveryEvery*f.m.settings.maxInactivity, true,
			fmt.Sprintf("no two delay recoveries closer than the interval: %s apart", sentAt[i]-sentAt[i-1]))
	}
	n := len(f.snapshots(pre))
	elapsed := f.m.mono() - started
	expect(t, n >= 4, true, fmt.Sprintf("the consumer flaps and is recovered now and then: %d", n))
	expect(t, n <= int(elapsed/time.Minute)+3, true, fmt.Sprintf("at most one a minute: %d in %s", n, elapsed))
	for _, c := range f.statusesOf(pre) {
		expect(t, c.cause != causeRecoveryFailed, true, "never down as failed")
	}
	expect(t, tr.failures, 0, "no failure count")
}

// A late sample still queued when the tick sends a lane's delay recovery: the machine had
// the evidence it had, and the recovery goes out into a backlog it has not seen yet. The
// actor handles the samples already queued before a tick (see TestActor_Tick...), which
// leaves only a sample posted after that look; when it is handled the late start is kept,
// the producer stays down when that recovery completes, and the next recovery follows after
// the minute, on evidence; the producer is then up.
func TestDelay_LateSampleHandledAfterTheRecoveryWentOutEndsInANormalState(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time: the evidence
	taken := f.stamp()
	generated := f.now().Add(-lateBy)
	f.advance(10 * time.Millisecond) // the tick asks, the late sample is still queued
	r := f.lastSnapshot(pre)
	expect(t, f.inFlight(pre), r.requestID, "the recovery went out")
	f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "the late start is kept")
	f.complete(r, 1)
	expect(t, tr.down, true, "down: the late start is not recovered")
	for f.m.mono() < tr.delayNotBefore {
		quietFor(f, time.Second, 1)
		f.live(1, pre, time.Second)
	}
	f.advance(time.Second)
	second := f.lastSnapshot(pre)
	expect(t, second.requestID != r.requestID, true, "one more recovery after the minute")
	f.complete(second, 1)
	expect(t, tr.down, false, "up")
	expect(t, f.m.hasGaps(tr) || tr.active != nil || f.m.anyLateStart(tr), false, "nothing is left")
}

// The same sample handled before the tick: the lane is late when the tick looks, and no
// recovery goes out into the backlog.
func TestDelay_LateSampleHandledBeforeTheTickSendsNoRecovery(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time: the evidence
	taken := f.stamp()
	generated := f.now().Add(-lateBy)
	f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0) // the actor handles the queued sample first
	before := len(f.snapshots(pre))
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before, "recoveries asked for")
	expect(t, laneOf(f, 1, pre).lateSet, true, "the late start is kept")
	expect(t, tr.down, true, "down")
}

// A delay recovery the API refuses is not asked for again before the interval is over: at
// most one recovery of what lateness may have dropped goes out in it, whatever became of
// the last. The refusal counts as any failed recovery, and the late start and the gap are
// kept.
func TestDelay_RefusedDelayRecoveryIsNotAskedForAgainBeforeTheInterval(t *testing.T) {
	f, from := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time again: the delay recovery goes out
	f.advance(10 * time.Millisecond)
	r := f.lastSnapshot(pre)
	expect(t, f.inFlight(pre), r.requestID, "the delay recovery is in flight")
	sentAt := tr.active.issuedMono
	expect(t, tr.delayNotBefore, sentAt+delayRecoveryEvery*f.m.settings.maxInactivity, "the next one not before")
	f.refuse(r)
	expect(t, tr.failures, 1, "counted as any failed recovery")
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "the gap is kept")
	expectTime(t, l.gap.from, from, "from where the lane was late")
	before := len(f.snapshots(pre))
	for f.m.mono() < tr.delayNotBefore-time.Second {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
			f.sessionAlive(1, pre)
			f.sessionAlive(1, live)
		}
		f.live(1, pre, time.Second)
		f.m.tick()
		expect(t, len(f.snapshots(pre)), before, "no request inside the interval")
	}
	expectDown(t, f, pre, true, "down meanwhile")
	for range 3 {
		f.clock.advance(time.Second)
		f.alive(pre)
		f.live(1, pre, time.Second)
		f.m.tick()
	}
	expect(t, len(f.snapshots(pre)), before+1, "asked again once the interval is over")
	expect(t, f.m.byID[pre].active.issuedMono >= sentAt+delayRecoveryEvery*f.m.settings.maxInactivity, true, "not sooner")
}

// A gap of another cause is not held back by the interval, and takes the delay gap with it.
func TestDelay_GapOfAnotherCauseIsAskedForInsideTheInterval(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.refuse(f.lastSnapshot(pre))
	before := len(f.snapshots(pre))
	f.m.session(sid(1)).lane(pre).gap.onlyLate = false // joined by another cause
	f.advance(6 * time.Second)
	f.alive(pre)
	f.advance(time.Second)
	expect(t, len(f.snapshots(pre)), before+1, "asked after the ordinary backoff")
	expect(t, f.m.mono() < tr.delayNotBefore, true, "inside the interval")
}

// A late delivery taken before several recoveries of the producer completed, handled after
// them, starts where the session was before it, not at the checkpoint the first completion
// left; also past the completions a lane keeps apart, and after an alive held behind it.
func TestDelay_LateDeliveryHandledAfterSeveralCompletionsStartsBeforeThem(t *testing.T) {
	for _, n := range []int{2, maxJumps + 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f, finished, late := quietThenLate(t)
			taken := f.stamp()
			for range n {
				f.clock.advance(10 * time.Millisecond)
				f.unsubscribed(pre)
				f.alive(pre)
				f.complete(f.lastSnapshot(pre), 1)
			}
			expect(t, laneOf(f, 1, pre).checkpoint.After(finished), true, "the completions moved the checkpoint")
			// an alive taken since, while the delivery has not settled: it settles nothing
			f.m.sessionAlive(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), true, true)
			late(taken)
			l := laneOf(f, 1, pre)
			expect(t, l.lateSet, true, "the delivery is late")
			expectTime(t, l.lateFrom, finished, "its start is before the completions")
		})
	}
}

// A recovery that covers a delay gap starts where the session was first found late, and
// names it: the delay recovery of a lane on time again, and one of another cause that takes
// along the late start of a lane waiting for the interval.
func TestDelay_RecoveryOfADelayGapNamesWhereTheSessionWasFirstFoundLate(t *testing.T) {
	for _, how := range []string{"on time again", "another cause"} {
		t.Run(how, func(t *testing.T) {
			f, from := lateLane(t)
			lateFor(f, 30*time.Second)
			if how == "another cause" {
				f.m.byID[pre].delayNotBefore = f.m.mono() + time.Hour // the lane waits for the interval
			}
			f.live(1, pre, time.Second)
			f.advance(10 * time.Millisecond)
			if how == "another cause" {
				expect(t, f.m.byID[pre].active == nil, true, "nothing asked for the lane alone")
				f.unsubscribed(pre)
			}
			a := f.m.byID[pre].active
			expect(t, a != nil, true, "a recovery in flight")
			expectTime(t, a.after, from, "it starts at the late start")
			expect(t, a.earlier[sid(1)], "where the session was first found late", "why it starts before the checkpoint")
		})
	}
}

// A late start kept provisionally (taken while a request that has delivered nothing yet is
// awaited) within the margin of the window's edge stops the net as a confirmed one does,
// though the checkpoint has moved well inside the window since.
func TestNet_ProvisionalLateStartInsideTheMarginOfTheWindowEdgeIsNotReset(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	l := f.m.session(sid(1)).lane(pre)
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	edge, _ := f.m.windowStart(f.m.byID[pre])
	l.checkpoint = pn.Add(-55 * time.Minute)
	f.recoverEvent(live) // awaited, nothing of it is taken
	before := f.calls()
	expect(t, f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)), -1, "a request")
	if !l.start().Before(edge.Add(resetWindowMargin)) || !l.checkpoint.After(edge.Add(resetWindowMargin+5*time.Minute)) {
		t.Fatalf("the provisional start %v must lie inside the margin of the window's edge %v and the checkpoint %v well outside it",
			l.start(), edge, l.checkpoint)
	}
	expect(t, f.calls(), before, "requests")
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.lagging(1), true, "the session lags")
	expect(t, f.logCount(notResetOutsideWindow), 1, "warnings of the net not resetting it")
}
