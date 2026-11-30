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
	expect(t, tr.settleUntil, time.Duration(0), "no window")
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
	expect(t, tr.settleUntil > f.m.mono(), true, "the completion waits to see whether the lane stays on time")

	var asked []int
	for want := 1; want <= 4; want++ {
		late()
		before := len(f.snapshots(pre))
		flap()
		expect(t, tr.failures, want, "failures: late again within the window")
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
	expect(t, f.lastStatus(pre).cause != causeRecoveryFailed || f.lastStatus(pre).down, true, "status")
	// the down for the failures in a row is told with its own cause
	seen := false
	for _, c := range causes(f.statusesOf(pre)) {
		seen = seen || c == causeRecoveryFailed
	}
	expect(t, seen, true, "the producer is down for the recoveries failing in a row")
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
	expect(t, tr.settleUntil, time.Duration(0), "the window is over")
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
	expect(t, tr.settleUntil > f.m.mono(), true, "the window is open")
	f.advance(time.Second)
	f.unsubscribed(pre)
	f.complete(f.lastSnapshot(pre), 1)
	expect(t, tr.settleUntil, time.Duration(0), "a plain completion ends the window")
	f.runWithAlives(lateBy + time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, tr.failures, 0, "late again after it costs nothing")
}

// A lane that is on time again with its producer up (it was enabled meanwhile, say)
// takes it down for the delay until the recovery completes.
func TestDelay_OnTimeAgainTakesAnUpProducerDown(t *testing.T) {
	f, _ := lateLane(t)
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second)
	f.m.byID[pre].down = false
	f.m.tick()
	expect(t, f.m.byID[pre].down, true, "down while the recovery is under way")
	expect(t, f.m.byID[pre].cause, causeProcessingDelay, "cause")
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
