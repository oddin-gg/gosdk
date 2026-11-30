package recovery

import (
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
	f.m.channelLost(sid(1))
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "the queue with the backlog is gone")
	expectTime(t, l.gap.from, from, "the gap starts where the lane was late from, earlier than the checkpoint")
	expect(t, l.checkpoint.After(from), true, "the checkpoint moved on")
	f.m.channelReopened(sid(1))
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
	expect(t, tr.settleOpen, false, "no window")
	// messages generated after the completion that are late set the start, there
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet, true, "a start from a message generated after the completion")
	expectTime(t, l.lateFrom, l.checkpoint, "at the checkpoint then")
}

// A lane that takes nothing for longer than the limit while alives flow sets the start,
// unless a recovery is in flight.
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
	expect(t, laneOf(f, 1, pre).lateSet, true, "the start once the recovery is over")

	g := upWith(t, all)
	g.runWithAlives(30 * time.Second)
	g.live(1, pre, 0)
	quiet(g)
	expect(t, laneOf(g, 1, pre).lateSet, true, "the start of a quiet lane")
	expectTime(t, laneOf(g, 1, pre).lateFrom, laneOf(g, 1, pre).checkpoint, "its checkpoint")
}

// A consumer that is late, on time and late again is asked for after each time it
// was on time, but the recovery that covered a late lane does not settle the count: a lane
// late again within the maximum inactivity of it counts as a failure, with the backoff
// and then the slow pace.
func TestDelay_FlappingConsumerIsBoundedByTheFailureBudget(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	flap := func() {
		f.advance(time.Second)
		f.live(1, pre, time.Second)
		f.advance(10 * time.Millisecond)
	}
	late := func() {
		// a message generated after the completion is late no sooner than the limit after it
		f.runWithAlives(lateBy + time.Second)
		f.live(1, pre, lateBy)
		f.advance(10 * time.Millisecond)
	}
	flap()
	expect(t, tr.failures, 0, "the first time on time costs nothing")
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.failures, 0, "failures after the completion")
	expect(t, tr.settleOpen && tr.settleUntil > f.m.mono(), true, "the completion waits to see whether the lane stays on time")

	var asked []int
	for want := 1; want <= 4; want++ {
		late()
		before := len(f.snapshots(pre))
		flap()
		expect(t, tr.failures, want, "failures: late again within the window")
		if want > recoveryReissues {
			expect(t, tr.down, true, "down for the slow retry")
			expect(t, tr.cause, causeRecoveryFailed, "cause of the slow retry")
		}
		expect(t, len(f.snapshots(pre)), before, "backoff: not asked at once")
		wait := backoff(firstReissueBackoff, want)
		if want > recoveryReissues {
			wait = slowRetryInterval
		}
		f.runWithAlives(wait - time.Second)
		expect(t, len(f.snapshots(pre)), before, "still waiting")
		f.runWithAlives(2 * time.Second)
		expect(t, len(f.snapshots(pre)), before+1, "asked after the backoff")
		asked = append(asked, int(wait/time.Second))
		f.complete(f.lastSnapshot(pre), 1)
	}
	expect(t, asked[3], int(slowRetryInterval/time.Second), "the slow pace after the re-issues")
}

// What the recovery of a late lane's gap did not reset is reset once the lane stays on
// time for the window.
func TestDelay_FailuresAreForgottenOnceTheLaneStaysOnTimePastTheWindow(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	tr.failures = 1 // an earlier failure of a recovery of the producer
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.failures, 1, "not reset at the completion of a recovery of a late lane's gap")
	f.runWithAlives(settleWindows*f.m.settings.maxInactivity + 2*time.Second)
	expect(t, tr.failures, 0, "reset once the lane stayed on time")
	expect(t, tr.settleOpen, false, "the window is over")
	// late again after the window: no failure
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 0, "late again after the window costs nothing")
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

// A plain recovery completing inside the window ends it: what comes after is not
// counted against the recovery of the late lane's gap.
func TestDelay_PlainCompletionEndsTheWindow(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.settleOpen && tr.settleUntil > f.m.mono(), true, "the window is open")
	f.advance(time.Second)
	f.unsubscribed(pre)
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.settleOpen, false, "a plain completion ends the window")
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 0, "late again after it costs nothing")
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

// A recovery that ends without completing may have replayed part of what it was asked
// for: what was generated before it ended is queued behind that, as behind a completed
// one, and sets no start either.
func TestDelay_MessagesQueuedBehindARecoveryThatFailedSetNoStart(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	queued := f.now()
	f.runWithAlives(time.Minute)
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
	return f, finished, func(taken Stamp) { f.m.processed(sid(1), pre, at, at, taken, 0) }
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
	f.m.sessionAlive(sid(1), pre, f.now(), f.now(), f.stamp(), true, true) // held: a delivery has not settled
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
			f.m.sessionAlive(sid(1), pre, at, at, f.stamp(), true, false)
		} else {
			f.m.processed(sid(1), pre, at, at, f.stamp(), 0)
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
	f.m.channelLost(sid(1))
	f.live(1, pre, 0) // a straggler of the old queue, handled after the loss
	for second := 1; second <= 40; second++ {
		f.clock.advance(time.Second)
		if second%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	f.m.channelReopened(sid(1))
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue that is gone")
	expect(t, f.lastSnapshot(pre).requestID, r.requestID, "no second recovery after the one of the loss")
}

// ---- the failure budget

// A lane found late inside the window that stays late past its end is charged when it
// catches up: the streak is kept, and the next request waits for the backoff.
func TestDelay_RelapseInsideTheWindowIsChargedAfterItEnds(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	deadline := tr.settleUntil
	// found late a few seconds before the window ends
	f.runWithAlives(deadline - f.m.mono() - 3*time.Second - 25*time.Second)
	f.runWithAlives(25 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).lateSet, true, "found late inside the window")
	lateFor(f, 10*time.Second)
	expect(t, f.m.mono() > deadline, true, "past the end of the window")
	expect(t, tr.failures, 0, "nothing charged yet")
	expect(t, laneOf(f, 1, pre).relapsed, true, "the relapse is kept")
	before := len(f.snapshots(pre))
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 1, "charged when it catches up")
	expect(t, len(f.snapshots(pre)), before, "the request waits for the backoff")
	f.runWithAlives(backoff(firstReissueBackoff, 1) + time.Second)
	expect(t, len(f.snapshots(pre)), before+1, "and goes after it")
}

// One failure for each recovery that completed: several flaps of a lane, or several
// lanes, inside one window charge once.
func TestDelay_OneFailurePerCompletedRecovery(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	f.runWithAlives(lateBy + time.Second) // what is generated after the completion is old by now
	for range 3 {
		f.live(1, pre, lateBy)
		f.advance(10 * time.Millisecond)
		f.advance(time.Second)
		f.live(1, pre, time.Second)
		f.advance(10 * time.Millisecond)
		f.advance(time.Second)
	}
	expect(t, f.m.mono() < tr.settleUntil, true, "all inside one window")
	expect(t, tr.failures, 1, "several flaps inside the window")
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
	expect(t, tr.settleOpen, false, "the completion is not that of a late lane's gap")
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
	f.m.connectionDown()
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
	f.m.sessionAlive(sid(1), pre, at, at, f.stamp(), true, held)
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
	taken := f.stamp()
	at := f.now().Add(-lateBy)
	return f, from, func() { f.m.processed(sid(1), pre, at, at, taken, 0) }
}

// A late delivery of a queue that was lost, handled while the channel is lost, or after it
// was bound again, records nothing: the loss recovery keeps the start, and the replacement
// queue's on-time sample asks for nothing more.
func TestDelay_LateDeliveryOfALostQueueRecordsNothing(t *testing.T) {
	for _, afterRebind := range []bool{false, true} {
		f, from, handle := lateDeliveryTakenBefore(t)
		f.clock.advance(10 * time.Millisecond)
		f.m.channelLost(sid(1))
		if !afterRebind {
			handle()
			expect(t, laneOf(f, 1, pre).lateSet, false, "handled while lost")
		}
		f.m.channelReopened(sid(1))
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
	f.m.processed(sid(1), pre, at, at, older, 0) // settled late: taken 21 s ago, on time then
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
// completion opens the settle window.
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
	expect(t, f.m.byID[pre].settleOpen, true, "the completion opens the settle window")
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
	f.m.processed(sid(1), pre, f.now(), f.now(), f.stamp(), 77) // a snapshot message of an event recovery
	f.alive(pre)
	f.advance(time.Second)
	expect(t, l.gap == nil, true, "no gap")
	expect(t, l.lateSet, true, "the start is kept")
	expect(t, len(f.snapshots(pre)), before, "nothing asked")
	f.live(1, pre, time.Second) // an on-time delivery is
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "asked once a delivery is on time")
}

// ---- the end of the settle window

// A window that ends while a recovery is in flight, or a gap waits, keeps the failures
// and does not close.
func TestDelay_SettleWindowEndingWhileBusyKeepsTheFailures(t *testing.T) {
	for _, gapWaits := range []bool{false, true} {
		f, _ := lateLane(t)
		tr := f.m.byID[pre]
		f.advance(time.Second)
		f.live(1, pre, time.Second)
		f.advance(10 * time.Millisecond)
		f.complete(f.lastSnapshot(pre), 1)
		tr.failures = 1
		deadline := tr.settleUntil
		if gapWaits {
			tr.retryAt = deadline + time.Hour
		}
		f.unsubscribed(pre)
		if !gapWaits {
			expect(t, tr.active != nil, true, "a recovery in flight")
			f.accept(f.lastSnapshot(pre))
		}
		for f.m.mono() <= deadline+time.Second {
			f.clock.advance(time.Second)
			if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
				f.alive(pre)
				f.alive(live)
				if tr.active != nil {
					f.processed(1, pre, f.now(), tr.active.requestID)
				}
			}
			f.m.tick()
		}
		expect(t, tr.failures, 1, "the failures are kept")
		expect(t, tr.settleOpen && tr.settleUntil == deadline, true, "the window stays")
	}
}

// The same for a queue lost with the connection, or replaced by a reset, as for a lost
// channel: a late delivery of the queue that is gone, handled after, records nothing.
func TestDelay_LateDeliveryOfAQueueLostWithTheConnectionRecordsNothing(t *testing.T) {
	f, _, handle := lateDeliveryTakenBefore(t)
	f.clock.advance(10 * time.Millisecond)
	f.m.connectionDown()
	handle()
	expect(t, laneOf(f, 1, pre).lateSet, false, "no start for a queue that is gone")
}

// A delivery taken while the channel was lost, handled after it was bound again, is of the
// queue that is gone too.
func TestDelay_LateDeliveryTakenWhileTheChannelWasLostRecordsNothing(t *testing.T) {
	f, _ := lateLane(t)
	lateFor(f, 40*time.Second)
	f.m.channelLost(sid(1))
	f.clock.advance(10 * time.Millisecond)
	taken := f.stamp()
	at := f.now().Add(-lateBy)
	f.clock.advance(10 * time.Millisecond)
	f.m.channelReopened(sid(1))
	f.m.processed(sid(1), pre, at, at, taken, 0)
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
	f.m.sessionAlive(sid(1), pre, at, at, older, true, false)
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
	f.m.processed(sid(1), pre, at, at, taken, 0)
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

// ---- the relapse belongs to the lane and to the recovery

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

// relapsedPair is two sessions, both found late. Session 1 is on time again, and the
// recovery of its gap completes, seen by both; it is late again inside the window
// (it relapsed), and session 2, whose lateness that recovery did not cover, is late.
func relapsedPair(t *testing.T) *feed {
	t.Helper()
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.live(2, pre, lateBy)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).gap != nil, true, "session 1 asks for what it may have missed")
	r := f.lastSnapshot(pre)
	f.complete(r, 1, 2)
	expect(t, f.m.byID[pre].settleOpen, true, "the window is open")
	quietFor(f, lateBy+time.Second, 1)
	f.live(1, pre, lateBy)
	f.live(2, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).relapsed, true, "session 1 relapsed")
	expect(t, laneOf(f, 2, pre).lateSet, true, "session 2 is late")
	return f
}

// A lane is charged for its own relapse only: another lane that was late already and
// catches up first is not, and the one that relapsed is charged when it catches up.
func TestDelay_RelapseIsChargedToTheLaneThatRelapsed(t *testing.T) {
	f := relapsedPair(t)
	tr := f.m.byID[pre]
	expect(t, laneOf(f, 2, pre).relapsed, false, "session 2's lateness was not covered by that recovery")
	f.advance(time.Second)
	f.live(2, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 0, "the other lane's catching up costs nothing")
	expect(t, laneOf(f, 1, pre).relapsed, true, "the relapse is still session 1's")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 1, "charged when session 1 catches up")
}

// The relapse goes with the lane that had it: when its session closes, another lane that
// is late is not charged for it.
func TestDelay_RelapseIsForgottenWithItsLane(t *testing.T) {
	f := relapsedPair(t)
	tr := f.m.byID[pre]
	f.close(1)
	f.advance(time.Second)
	f.live(2, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 0, "nothing charged for a lane that is gone")
}

// The same for a lane whose queue is lost.
func TestDelay_RelapseIsForgottenWithItsQueue(t *testing.T) {
	f := relapsedPair(t)
	tr := f.m.byID[pre]
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	expect(t, laneOf(f, 1, pre).relapsed, false, "the queue the relapse was seen on is gone")
	f.advance(time.Second)
	f.live(2, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 0, "nothing charged")
}

// Evidence taken before a recovery completed cannot show that it failed to settle the
// lane: a late delivery taken before it was asked for, handled after it completed, is
// not a relapse.
func TestDelay_DeliveryTakenBeforeTheRecoveryIsNoRelapse(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	taken := f.stamp()
	generated := f.now().Add(-lateBy)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	r := f.lastSnapshot(pre)
	f.complete(r, 1)
	f.m.processed(sid(1), pre, generated, generated, taken, 0) // taken before it was asked for
	expect(t, laneOf(f, 1, pre).lateSet, true, "it is late evidence")
	expect(t, laneOf(f, 1, pre).relapsed, false, "but no relapse")
	f.advance(10 * time.Millisecond) // the lane is on time again
	expect(t, tr.failures, 0, "nothing charged")
}

// A delivery taken inside the window and handled after the tick ended it is a relapse
// all the same: it is judged by when it was taken.
func TestDelay_DeliveryTakenInTheWindowAndHandledAfterItIsARelapse(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.complete(f.lastSnapshot(pre), 1)
	f.runWithAlives(tr.settleUntil - f.m.mono() - 2*time.Second)
	taken := f.stamp()
	generated := f.now().Add(-lateBy)
	f.runWithAlives(5 * time.Second)
	expect(t, tr.settleOpen, false, "the tick ended the window")
	f.m.processed(sid(1), pre, generated, generated, taken, 0)
	expect(t, laneOf(f, 1, pre).relapsed, true, "a relapse")
	f.advance(10 * time.Millisecond) // the lane is on time again
	expect(t, tr.failures, 1, "charged")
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
				f.m.channelLost(sid(1))
			default:
				f.m.session(sid(1)).underway = 1
				f.m.resetDone(sid(1), 1, true)
			}
			expect(t, l.hasLoss, true, "the loss is remembered")
			f.m.rewind(pre, late.Add(5*time.Minute)) // a later seed, between the two
			expectTime(t, l.gap.from, late, "the gap starts where the loss began, at the late start")
			if how == "channel lost" {
				f.m.channelReopened(sid(1))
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

// ---- orderings the machine cannot tell apart

// The consuming goroutine and the actor are two: the machine reads a delivery's take
// stamp, and the order in which the actor handles facts. Three orderings cannot be told
// from the right one without the transport tagging each delivery with its queue and each
// completion with the consumer's own stamp. Each costs one delay recovery that is not
// asked for, or one sent into a backlog, and leaves the lane and the producer in a normal
// state: these tests pin where each ends.

// A delivery of the replacement queue handled before the fact that announces the queue
// is not evidence: the delay it showed is not kept, the recovery of the loss is asked
// for as for any other, and the producer is up once it completes.
func TestDelay_DeliveryOfTheNewQueueHandledBeforeItsAnnouncementEndsInANormalState(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.m.channelLost(sid(1))
	generated := f.now().Add(-lateBy)
	f.m.processed(sid(1), pre, generated, generated, f.stamp(), 0) // taken on the new queue
	f.m.channelReopened(sid(1))
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "the delay it showed is not kept")
	r := f.lastSnapshot(pre)
	expect(t, f.inFlight(pre), r.requestID, "the recovery of the loss is asked for")
	f.complete(r, 1)
	f.advance(10 * time.Millisecond)
	expect(t, tr.down, false, "up")
	expect(t, f.m.hasGaps(tr) || tr.active != nil, false, "nothing is left")
}

// A live message taken after the consumer saw snapshot_complete, and handled after the
// actor did, is judged by the replay that ended at the actor's now: it is behind it.
// The delay it showed is not kept, and the lane ends on time with the producer up.
func TestDelay_LiveMessageTakenBeforeTheCompletionWasHandledEndsInANormalState(t *testing.T) {
	f := upWith(t, all)
	quietFor(f, 30*time.Second)
	tr := f.m.byID[pre]
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	quietFor(f, 5*time.Second)
	generated := f.now()
	quietFor(f, 25*time.Second)
	taken := f.stamp()
	f.snapshotComplete(1, pre, r.requestID) // the actor handles it now
	f.m.processed(sid(1), pre, generated, generated, taken, 0)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "behind the replay that ended at the actor's now")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.down, false, "up")
	expect(t, f.m.hasGaps(tr) || tr.active != nil, false, "nothing is left")
}

// A late sample still queued when a waiting delay recovery's backoff ends: the recovery
// goes out into the backlog, and covers the gap, so the late start the sample sets is
// kept. The producer stays down when it completes, and one more recovery follows once
// the lane is on time, after which the producer is up.
func TestDelay_LateSampleHandledAfterTheBackoffEndedEndsInANormalState(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	tr.retryAt = f.m.mono() + 10*time.Second
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "the gap waits for its backoff")
	taken := f.stamp()
	generated := f.now().Add(-lateBy)
	quietFor(f, 15*time.Second) // the backoff ends and the recovery goes out
	r := f.lastSnapshot(pre)
	expect(t, f.inFlight(pre), r.requestID, "sent before the sample was handled")
	f.m.processed(sid(1), pre, generated, generated, taken, 0)
	expect(t, l.lateSet, true, "the late start is kept")
	f.complete(r, 1)
	expect(t, tr.down, true, "down: the late start is not recovered")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	second := f.lastSnapshot(pre)
	expect(t, second.requestID != r.requestID, true, "one more recovery once on time")
	f.complete(second, 1)
	expect(t, tr.down, false, "up")
	expect(t, f.m.hasGaps(tr) || tr.active != nil || f.m.anyLateStart(tr), false, "nothing is left")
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
			taken := f.stamp()
			generated := f.now().Add(-lateBy)
			lastAt := l.lastAt
			f.advance(time.Second)
			if how == "lost" {
				f.m.channelLost(sid(1))
				f.m.channelReopened(sid(1))
			} else {
				f.m.session(sid(1)).underway = 1
				f.m.resetDone(sid(1), 1, true)
			}
			f.m.sessionAlive(sid(1), pre, generated, generated, taken, true, false)
			expect(t, l.lateSet, false, "no late start")
			expect(t, l.lastAt, lastAt, "no take")
			expect(t, l.hasAge, false, "no age of the new queue")
		})
	}
}
