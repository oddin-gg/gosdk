package recovery

import (
	"fmt"
	"slices"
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

// takeReplay has session n take messages of the replay of request id of producer p for d,
// one a second, with the producers' alives on the alive channel: the session spends d on
// replayed messages, and what waited behind them is excused for that much of its wait.
func takeReplay(f *feed, n, p, id int, d time.Duration) {
	for range int(d / time.Second) {
		f.processed(n, p, f.now().Add(-time.Hour), id)
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
}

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

// A recovery in flight excuses nothing by itself: a late delivery taken while it is awaited,
// with no replayed message taken in its wait, is a genuine late start. The status says late,
// as it always did.
func TestDelay_RecoveryInFlightExcusesNothingByItself(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.late, true, "late for the status")
	expect(t, f.m.byID[pre].delayed, true, "the flag")
	expect(t, l.lateSet && l.genuine, true, "a genuine late start")
}

// A long replay delays the live messages queued behind it. Right after it the lane is
// late for the status, as it always was, until it has worked through them; the time the
// session spent on the replay excuses their wait, so the start they set is not genuine and
// is dropped once the lane is on time: no second recovery, and the failure count stays.
func TestDelay_MessagesQueuedBehindAReplayAreLateForTheStatusButAskNothing(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	// the replay takes a minute: what is generated meanwhile queues behind it
	queued := f.now()
	takeReplay(f, 1, pre, r.requestID, time.Minute)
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
	expect(t, l.lateSet, true, "a possible start")
	expect(t, l.genuine, false, "not genuine: the replay explains the wait")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet, false, "dropped once on time")
	expectDown(t, f, pre, false, "up once on time, with no recovery")
	expect(t, f.lastStatus(pre).cause, causeDelayStabilized, "cause")
	expect(t, len(f.snapshots(pre)), before, "no second recovery")
	expect(t, tr.failures, 0, "failures")
	// a late message with no replay in its wait sets a genuine start, there
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet && l.genuine, true, "a genuine start from a message with no replay in its wait")
	expectTime(t, l.lateFrom, l.checkpoint, "at the checkpoint then")
}

// A lane that takes nothing for longer than the limit while alives flow sets the start at
// the checkpoint it had at its last take, a recovery in flight or not: a request excuses
// nothing. The silence is genuine unless the session spent it on replayed messages; a start
// that is not is dropped once the lane is on time, and nothing is asked.
func TestDelay_QuietLaneSetsTheStartAlsoWhileARecoveryIsInFlight(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	f.unsubscribed(pre)
	quietFor(f, 30*time.Second)
	l := laneOf(f, 1, pre)
	expect(t, l.late, true, "late for the status in flight")
	expect(t, l.lateSet && l.genuine, true, "a genuine start in flight")
	expectTime(t, l.lateFrom, l.checkpoint, "its checkpoint")

	g := upWith(t, all)
	g.runWithAlives(30 * time.Second)
	g.live(1, pre, 0)
	g.unsubscribed(live)
	r := g.lastSnapshot(live)
	g.accept(r)
	takeReplay(g, 1, live, r.requestID, 30*time.Second) // the session is on the other producer's replay
	lg := laneOf(g, 1, pre)
	expect(t, lg.lateSet, true, "a start of the quiet lane")
	expect(t, lg.genuine, false, "not genuine: the silence was the replay's")
	g.complete(r, 1)
	before := len(g.snapshots(pre))
	g.live(1, pre, time.Second)
	g.advance(10 * time.Millisecond)
	expect(t, lg.lateSet, false, "dropped once on time")
	expectCalls(t, g, pre, before, "nothing asked")
	expectDown(t, g, pre, false, "up")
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

// What waited behind the replay of a recovery that then failed is excused for the time the
// session spent on that replay, as behind any.
func TestDelay_MessagesQueuedBehindARecoveryThatFailedAreExcusedForItsReplay(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	queued := f.now()
	takeReplay(f, 1, pre, r.requestID, time.Minute) // its snapshot was delivered
	f.refuse(r)
	for range 5 {
		f.advance(time.Second)
		f.processed(1, pre, queued.Add(10*time.Second), 0)
	}
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.late, true, "late for the status")
	expect(t, l.lateSet && !l.genuine, true, "a possible start, not genuine")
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

// A delayed alive handled between a delivery's take and its judgment makes the offset larger
// and the delivery younger; the offset known at the take (Stamp.offset) keeps it late, for a
// delivery, for an alive held behind a message not reported yet, and for the age the lane
// records.
func TestDelay_DelayedAliveHandledAfterTheTakeDoesNotHideALateSample(t *testing.T) {
	for _, kind := range []string{"delivery", "held alive"} {
		for _, knownAtTake := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s known=%v", kind, knownAtTake), func(t *testing.T) {
				f, finished, _ := quietThenLate(t)
				taken := f.stamp()
				if knownAtTake {
					// the alive channel's last offset at the take: the producer's clock is the SDK's
					taken.offset, taken.known = clockOffset{skew: wallMinusMono(taken)}, true
				}
				f.clock.advance(10 * time.Millisecond)
				// an alive 10 s old when received: the offset now is 10 s
				f.m.alive(pre, f.now().Add(-10*time.Second), f.now().Add(-10*time.Second), f.stamp(), true)
				at := finished.Add(100 * time.Millisecond)
				if kind == "delivery" {
					f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
				} else {
					f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, taken, true, true)
					f.m.sessionAlive(sid(1), f.gen(1), pre, f.now(), f.now(), f.stamp(), true, false) // settles the held one
				}
				l := laneOf(f, 1, pre)
				expect(t, l.lateSet, knownAtTake, "the late sample is recorded exactly when its offset at the take is known")
				if knownAtTake {
					expectTime(t, l.lateFrom, finished, "its start")
				}
			})
		}
	}
	// the age the lane records is the larger one
	f, finished, _ := quietThenLate(t)
	taken := f.stamp()
	taken.offset, taken.known = clockOffset{skew: wallMinusMono(taken)}, true
	f.clock.advance(10 * time.Millisecond)
	f.m.alive(pre, f.now().Add(-10*time.Second), f.now().Add(-10*time.Second), f.stamp(), true)
	at := finished.Add(100 * time.Millisecond)
	f.m.processed(sid(1), f.gen(1), pre, at, at, taken, 0)
	if age := laneOf(f, 1, pre).age; age <= f.m.settings.maxInactivity {
		t.Errorf("recorded age %s, want the age by the offset at the take, above %s", age, f.m.settings.maxInactivity)
	}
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
	// one taken after the request went out counts too: no replayed message is in its wait
	g, _, glate := quietThenLate(t)
	g.clock.advance(10 * time.Millisecond)
	g.unsubscribed(pre)
	glate(g.stamp())
	expect(t, laneOf(g, 1, pre).lateSet && laneOf(g, 1, pre).genuine, true, "counted: a request is no replay")
}

// Each session is judged by what it took: one past its own completion that waited with
// nothing replayed records a genuine start, while another session that spent its wait on
// the replay is excused.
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
	for range 30 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			for _, p := range []int{pre, live} {
				f.alive(p)
				f.sessionAlive(1, p)
			}
		}
		f.processed(2, pre, f.now().Add(-time.Hour), r.requestID)
		f.m.tick()
	}
	f.live(1, pre, lateBy)
	expect(t, laneOf(f, 1, pre).lateSet && laneOf(f, 1, pre).genuine, true, "session 1 is late on what it took after its replay")
	f.live(2, pre, lateBy)
	expect(t, laneOf(f, 2, pre).genuine, false, "session 2 spent its wait on its own replay")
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

// A lane on time again whose gap of another reason waits to be asked for joins its late start
// into that gap (lateAgain): the joined gap is not only the lateness's, and a lane late again
// does not take it back into its late start, which would hold the other reason's gap back
// with it.
func TestDelay_GapOfAnotherReasonJoinedOnTimeAgainIsNotTakenBack(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	tr.retryAt = f.m.mono() + time.Minute // nothing goes out meanwhile
	l := laneOf(f, 1, pre)
	other := f.now().Add(-time.Minute)
	l.gap = f.m.openGap(l.gap, other, false, causeChannelLost) // another reason's gap, waiting
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, l.gap != nil && l.gap.fromLate && !l.gap.onlyLate, true, "the late start joined the other reason's gap")
	f.advance(time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	expect(t, l.gap != nil, true, "the joined gap stays")
	expectTime(t, l.gap.from, other, "the joined gap's start")
}

// bothLate is two sessions of these interests, both producers up, and both sessions' lanes of
// the prematch producer found late: the earlier of their late starts is returned.
func bothLate(t *testing.T, first, second types.MessageInterest) (*feed, time.Time) {
	t.Helper()
	f := newFeed(t)
	f.open(1, first)
	f.open(2, second)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.live(2, pre, lateBy)
	f.advance(10 * time.Millisecond)
	for _, n := range []int{1, 2} {
		expect(t, laneOf(f, n, pre).lateSet, true, fmt.Sprintf("session %d keeps a late start", n))
	}
	return f, earlierOf(laneOf(f, 1, pre).lateFrom, laneOf(f, 2, pre).lateFrom)
}

// oneCaughtUpWhileTheOtherIsLate has session onTime on time and session late still late, a
// message each a second for half a minute, the alives every ten: nothing is asked meanwhile.
func oneCaughtUpWhileTheOtherIsLate(t *testing.T, f *feed, onTime, late int) {
	t.Helper()
	before := len(f.snapshots(pre))
	for second := range 30 {
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.live(onTime, pre, time.Second)
		f.live(late, pre, lateBy)
		f.m.tick()
		expect(t, len(f.snapshots(pre)), before, fmt.Sprintf("nothing asked while session %d is late, second %d", late, second))
	}
	g := laneOf(f, onTime, pre).gap
	expect(t, g != nil && g.onlyLate, true, "the gap of the session on time waits")
	expect(t, laneOf(f, late, pre).lateSet, true, "the late session keeps its start")
	expectDown(t, f, pre, true, "down for the delay")
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "cause")
}

// bothOnTimeAndRecovered has both sessions on time: one recovery from the earlier late start,
// which both await, and the producer up once both took its snapshot_complete.
func bothOnTimeAndRecovered(t *testing.T, f *feed, from time.Time) {
	t.Helper()
	before := len(f.snapshots(pre))
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second)
	f.live(2, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expect(t, len(f.snapshots(pre)), before+1, "one recovery once both are on time")
	r := f.lastSnapshot(pre)
	expectTime(t, r.after, from, "from the earlier late start")
	expect(t, laneOf(f, 1, pre).lateSet || laneOf(f, 2, pre).lateSet, false, "both starts covered")
	f.complete(r, 2)
	expect(t, f.inFlight(pre), r.requestID, "it awaits session 1 too")
	f.complete(r, 1)
	expectDown(t, f, pre, false, "up once both have it")
	expect(t, len(f.snapshots(pre)), before+1, "nothing more asked")
}

// Two sessions late; session 1 catches up while session 2 is still late. The delay recovery
// goes to both, and would land behind session 2's backlog, whose snapshot_complete the queue's
// limit could drop with it: it waits until session 2 is on time too, and then one recovery
// covers both late starts.
func TestDelay_ASessionOnTimeWaitsWhileAnotherIsStillLateAndOneRecoveryCoversBoth(t *testing.T) {
	f, from := bothLate(t, all, all)
	oneCaughtUpWhileTheOtherIsLate(t, f, 1, 2)
	bothOnTimeAndRecovered(t, f, from)
}

// The same for a prematch session paired with a session of all messages, which both receive
// the prematch producer and both await its recovery: the second catches up first, and nothing
// goes out while the prematch one is still late.
func TestDelay_ASessionOnTimeWaitsForThePrematchSessionStillLate(t *testing.T) {
	f, from := bothLate(t, prematch, all)
	oneCaughtUpWhileTheOtherIsLate(t, f, 2, 1)
	bothOnTimeAndRecovered(t, f, from)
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

// A late alive held behind a message not reported yet is judged once the session reports
// something taken after it: until then it is a possible start, in the lane's start, and it
// moves no checkpoint.
func TestDelay_HeldLateAliveIsJudgedOnceTheSessionReportsPastItAndMovesNoCheckpoint(t *testing.T) {
	f, finished, _ := quietThenLate(t)
	aliveLate(f, finished, true)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "not judged yet")
	expectTime(t, l.start(), finished, "but a possible start")
	expectTime(t, l.checkpoint, finished, "the checkpoint stays where the unsettled delivery keeps it")
	f.clock.advance(10 * time.Millisecond)
	f.sessionAlive(1, live) // taken after it, not held: everything before it has been reported
	expect(t, l.lateSet && l.genuine, true, "judged: nothing replayed in its wait")
	expectTime(t, l.lateFrom, finished, "the start")
}

// An alive generated before the producer's last recovery ended is judged as any delivery:
// with no replayed message taken in its wait it is a genuine late start.
func TestDelay_AliveGeneratedBeforeTheLastRecoveryEndedIsJudgedAsAnyDelivery(t *testing.T) {
	f, finished, _ := quietThenLate(t)
	f.unsubscribed(pre)
	f.complete(f.lastSnapshot(pre), 1)
	aliveLate(f, finished, false) // generated before the recovery completed
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "a genuine late start")
	expectTime(t, l.lateFrom, l.checkpoint, "the checkpoint the completion moved, before the alive was taken")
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
		f.processed(2, pre, f.now().Add(-time.Hour), r.requestID) // session 2 takes the replay
		f.m.tick()
	}
	expect(t, f.m.byID[pre].active != nil, true, "still in flight")
	expect(t, laneOf(f, 1, pre).lateSet && laneOf(f, 1, pre).genuine, true, "the session past its completion is quiet")
	expect(t, laneOf(f, 2, pre).lateSet, false, "the session that takes the replay is not")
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

// What a session took late after spending its wait on a replay is excused for that time;
// what it took late with nothing replayed in its wait is a genuine start, before or after
// the marker.
func TestDelay_WaitSpentOnTheReplayIsExcusedAndTheRestIsNot(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	takeReplay(f, 1, pre, r.requestID, 25*time.Second)
	f.live(1, pre, 22*time.Second) // waited behind the replay
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "a possible start")
	expect(t, l.genuine, false, "excused: its wait was the replay's")
	f.snapshotComplete(1, pre, r.requestID)
	f.runWithAlives(25 * time.Second)
	expect(t, l.lateSet, false, "dropped once on time")
	f.live(1, pre, 22*time.Second) // nothing replayed in its wait
	expect(t, l.lateSet && l.genuine, true, "a genuine start")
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
			f.m.rewind(pre, late.Add(5*time.Minute), f.stamp()) // a later seed, between the two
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

// The net checks its reset against where the reset's own drop starts, the session's
// processing point, not against a late start before it: what the queue's limit may have
// dropped from there is gone, or was delivered, whether the reset is made or not. A lane
// late since nine minutes inside a 60-minute window's edge, or since before the edge, its
// checkpoint well inside, falls behind: the net asks for its recoveries and resets it, and
// the recovery after the reset starts at the late start, clamped to the window. Refused,
// the session would lag, and the late start would be asked for only once the lane is on
// time again, from a window that has moved on.
func TestNet_LateStartInsideTheMarginOfTheWindowEdgeDoesNotStopTheReset(t *testing.T) {
	for _, c := range []struct {
		name   string
		inside time.Duration // the late start's distance from the window's edge at the start
	}{
		{"nine minutes inside the edge", 9 * time.Minute},
		{"ten minutes before the edge", -10 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := upNetWithWindow(t, 60)
			f.runFor(40 * time.Minute)
			l := f.m.session(sid(1)).lane(pre)
			edge, _ := f.m.windowStart(f.m.byID[pre])
			late := edge.Add(c.inside)
			l.lateSet, l.lateFrom, l.genuine = true, late, true
			before := f.calls()
			expect(t, f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)) > 0, true, "a request")
			expect(t, l.checkpoint.After(edge.Add(resetWindowMargin+20*time.Minute)), true, "the checkpoint well inside the window")
			expect(t, f.lagging(1), false, "the session lags")
			expect(t, f.logCount(notResetOutsideWindow), 0, "warnings of the net not resetting it")
			f.accept(f.lastSnapshot(pre))
			f.accept(f.lastSnapshot(live))
			expectSessions(t, f.resetSessions(), []int{1}, "resets")
			asked := f.calls()
			f.resetDone()
			f.aliveBoth()
			expect(t, f.calls() > asked, true, "a recovery after the reset")
			want := late
			if edgeNow, _ := f.m.windowStart(f.m.byID[pre]); edgeNow.After(want) {
				want = edgeNow.Add(windowEdgeMargin)
			}
			expectTime(t, f.lastSnapshot(pre).after, want, "the recovery after the reset starts at the late start, clamped to the window")
		})
	}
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

func lateOtherProducer(t *testing.T, start func(f *feed) (id int, end func())) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	tr := f.m.byID[pre]
	id, end := start(f)
	takeReplay(f, 1, live, id, lateBy)
	f.live(1, pre, lateBy) // queued behind the replay of the other producer
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, tr.delayed, true, "the status is judged as before: the lane is late")
	expect(t, l.lateSet && !l.genuine, true, "a start, not genuine: it waited behind the replay")
	end()
	before := len(f.snapshots(pre))
	f.runWithAlives(lateBy + time.Second)
	expect(t, l.lateSet, false, "dropped once on time")
	f.live(1, pre, lateBy) // nothing replayed in its wait
	f.advance(10 * time.Millisecond)
	expect(t, l.lateSet && l.genuine, true, "a genuine start for what waited behind no replay")
	expect(t, len(f.snapshots(pre)), before, "no recovery of the producer meanwhile")
}

func TestDelay_ReplayOfAnotherProducerOnTheQueueSetsNoStart(t *testing.T) {
	lateOtherProducer(t, func(f *feed) (int, func()) {
		f.unsubscribed(live)
		r := f.lastSnapshot(live)
		f.accept(r)
		return r.requestID, func() { f.snapshotComplete(1, live, r.requestID) }
	})
}

func TestDelay_EventRecoveryOnTheQueueSetsNoStart(t *testing.T) {
	lateOtherProducer(t, func(f *feed) (int, func()) {
		id := f.recoverEvent(live)
		f.m.answered(id, nil)
		return id, func() { f.snapshotComplete(1, live, id) }
	})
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
	l.lateSet, l.lateFrom, l.lateAt, l.genuine = true, late, f.m.mono(), true // found late there, as the next delivery would
	f.m.byID[pre].retryAt = f.m.mono() + time.Hour                            // the first request waits
	f.clock.advance(10 * time.Minute)
	f.alive(pre)
	f.live(1, pre, time.Second) // on time again
	f.advance(10 * time.Millisecond)
	expect(t, l.gap != nil && l.gap.fromLate, true, "the delay gap is open, with the seed gap")
	expect(t, l.lateSet, false, "the start is used")
	f.m.rewind(pre, late.Add(5*time.Minute), f.stamp()) // a later seed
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

// A gap of the producer's own, which an unsubscribed alive opens, beside a lane's delay gap
// that waits for the interval, is asked for as soon as the ordinary rules allow: the
// delay gap that lateness alone opened does not hold it back.
func TestDelay_ProducerGapBesideAWaitingDelayGapIsAskedForInsideTheInterval(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	f.refuse(f.lastSnapshot(pre))
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "the delay gap waits")
	f.advance(6 * time.Second) // past the ordinary backoff
	f.alive(pre)
	f.advance(time.Second)
	before := len(f.snapshots(pre))
	expect(t, f.m.delayHeld(tr, f.m.mono()), true, "the delay gap alone is held for the interval")
	f.unsubscribed(pre)
	expect(t, len(f.snapshots(pre)), before+1, "the producer's gap is asked for at once")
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

// A lane on time again with a genuine late start, waiting for the interval, when the net
// asks for its producer before a reset: the net's gap already starts at the late start, and
// the late start folded into it at the request leaves it the net's, so the reset is made.
func TestNet_LateStartFoldedIntoTheNetsGapLeavesTheResetToBeMade(t *testing.T) {
	f := upNet(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	l := laneOf(f.feed, 1, pre)
	tr := f.m.byID[pre]
	// found late there before, genuine, on time since, and the last delay recovery went out
	// less than the interval ago
	l.lateSet, l.lateFrom, l.genuine, l.lateAt = true, l.checkpoint.Add(-time.Minute), true, f.m.mono()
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
	expect(t, l.gap != nil && l.gap.pendingReset, true, "the prematch lane's gap is the net's")
	f.accept(f.lastSnapshot(pre))
	f.accept(f.lastSnapshot(live))
	expectSessions(t, f.resetSessions(), []int{1}, "resets")
}

// A delay gap that waits for the interval does not go out between two looks at the clock
// once its lane has taken nothing for longer than the limit: the lane is late again, and
// the next look takes the gap back into the start.
func TestDelay_WaitingDelayGapIsNotAskedForOnceItsLaneTurnedQuietBetweenTwoTicks(t *testing.T) {
	f, from := lateLane(t)
	tr := f.m.byID[pre]
	tr.retryAt = f.m.mono() + 10*time.Minute // the request waits for its backoff
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "a delay gap waits")
	tr.retryAt = 0 // nothing holds it back by time any more
	before := len(f.snapshots(pre))
	// the session takes nothing; just past the limit, before the tick, an alive asks
	f.clock.advance(maxInactivityOf(f) - (f.m.mono() - l.lastAt) + time.Millisecond)
	f.alive(pre)
	expectCalls(t, f, pre, before, "no recovery into a lane that turned quiet")
	f.m.tick()
	expect(t, l.gap == nil && l.lateSet, true, "the tick takes the gap back into the start")
	expectTime(t, l.lateFrom, from, "the earliest start")
}

func maxInactivityOf(f *feed) time.Duration { return f.m.settings.maxInactivity }

// A session's lane takes its last live message, a recovery that another session's loss asked
// for completes and moves the lane's checkpoint past that take (its snapshot was empty), and
// the lane takes nothing more while alives flow: it turns quiet, and the feed closes before
// the next look at the clock would have kept where it was late from. The close looks itself:
// the published resume point goes back to the checkpoint the lane had at its last take, as
// the look at the clock would have taken it.
func TestDelay_LaneTurnedQuietSinceTheLastTickTakesTheResumePointBackAtTheClose(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.clock.advance(5 * time.Second)
	lastTake := f.now()
	f.processed(1, pre, lastTake, 0)
	f.processed(2, pre, lastTake, 0)
	f.clock.advance(time.Second)
	f.lost(2)
	f.reopened(2)
	f.alive(pre)
	f.complete(f.lastSnapshot(pre), 1, 2)
	f.processed(2, pre, f.now(), 0)
	cp, _ := f.checkpoint(1, pre)
	expect(t, cp.After(lastTake), true, "the completion moved the lane's checkpoint past its last take")
	// no tick: alives on the alive channel, session 1 quiet, session 2 taking
	for range 3 {
		f.clock.advance(8 * time.Second)
		f.alive(pre)
		f.processed(2, pre, f.now(), 0)
	}
	expect(t, f.m.quiet(f.m.byID[pre], f.m.session(sid(1)).lane(pre), f.m.mono()), true, "session 1's lane quiet")
	f.m.beginClosing()
	f.m.publishResumePoints()
	got, _ := f.out.lastPoint(pre)
	expect(t, got.After(lastTake), false, "the resume point at the close "+fmtTime(got)+" after the lane's last take "+fmtTime(lastTake))
}

// ---- the delayed flag told when the producer goes down or up between ticks

// publicOf are the public statuses of producer p.
func publicOf(f *feed, p int) []statusChange {
	return slices.DeleteFunc(slices.Clone(f.publicStatuses()), func(c statusChange) bool { return c.producerID != p })
}

// Two sessions take a late message between two ticks and one catches up before the tick:
// the tick takes the producer down for the processing delay and tells that a session is
// late now, though the last tick found none.
func TestDelay_ASessionOnTimeAgainWhileAnotherIsLateTellsDelayed(t *testing.T) {
	for _, caughtUp := range []int{1, 2} {
		t.Run(fmt.Sprintf("session %d catches up", caughtUp), func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.bothUp(1, 2)
			f.runWithAlives(30 * time.Second)
			before := len(publicOf(f, pre))
			f.live(1, pre, lateBy)
			f.live(2, pre, lateBy)
			f.clock.advance(time.Second)
			f.live(caughtUp, pre, time.Second)
			f.m.tick()
			pub := publicOf(f, pre)[before:]
			expect(t, len(pub), 1, "public statuses at the tick")
			expect(t, pub[0].down, true, "down")
			expect(t, pub[0].delayed, true, "delayed")
			expect(t, pub[0].cause, causeProcessingDelay, "cause")
			told := len(publicOf(f, pre))
			f.clock.advance(time.Second)
			f.m.tick()
			expect(t, len(publicOf(f, pre)), told, "no public status at the next tick")
		})
	}
}

// One session takes a late message and catches up before the tick while the other was never
// late: the producer goes down for the processing delay, not delayed.
func TestDelay_ASessionOnTimeAgainAloneTellsNotDelayed(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	before := len(publicOf(f, pre))
	f.live(1, pre, lateBy)
	f.live(2, pre, time.Second)
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second)
	f.m.tick()
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the tick")
	expect(t, pub[0].down, true, "down")
	expect(t, pub[0].delayed, false, "not delayed")
	expect(t, pub[0].cause, causeProcessingDelay, "cause")
	told := len(publicOf(f, pre))
	f.clock.advance(time.Second)
	f.m.tick()
	expect(t, len(publicOf(f, pre)), told, "no public status at the next tick")
}

// A recovery completes between two ticks right after the session's first late message: the
// producer goes down for the processing delay and tells that the session is late now.
func TestDelay_ACompletionAfterAFirstLateMessageTellsDelayed(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	before := len(publicOf(f, pre))
	f.snapshotComplete(1, pre, r.requestID)
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the completion")
	expect(t, pub[0].down, true, "down")
	expect(t, pub[0].delayed, true, "delayed")
	expect(t, pub[0].cause, causeProcessingDelay, "cause")
	expect(t, f.m.byID[pre].delayed, false, "the completion does not write the flag")
	told := len(publicOf(f, pre))
	f.advance(10 * time.Millisecond)
	expect(t, len(publicOf(f, pre)), told, "no public status at the next tick")
}

// A tick sees the session late during a recovery; the session catches up and the recovery
// completes before the next tick: the completion tells the producer down for the processing
// delay and not delayed, and the next tick keeps it down and asks for one recovery without a
// status.
func TestDelay_ACompletionAfterTheSessionCatchesUpTellsNotDelayed(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond) // the tick sees the session late during the recovery
	expect(t, f.m.byID[pre].delayed, true, "the tick found the session late")
	before := len(publicOf(f, pre))
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second) // the session catches up before the next tick
	f.snapshotComplete(1, pre, r.requestID)
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the completion")
	expect(t, pub[0].down, true, "down")
	expect(t, pub[0].delayed, false, "not delayed")
	expect(t, pub[0].cause, causeProcessingDelay, "cause")
	expect(t, f.m.byID[pre].delayed, true, "the completion does not write the flag")
	told := len(publicOf(f, pre))
	asked := len(f.snapshots(pre))
	f.clock.advance(time.Second)
	f.m.tick()
	expect(t, f.isDown(pre), true, "still down at the next tick")
	expect(t, len(f.snapshots(pre)), asked+1, "one recovery asked at the next tick")
	expect(t, len(publicOf(f, pre)), told, "no public status at the next tick")
}

// A recovery completes while the producer is down and no session was ever late: the producer
// is up, not delayed.
func TestDelay_ACompletionWithNoLateSessionTellsUpNotDelayed(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	before := len(publicOf(f, pre))
	f.snapshotComplete(1, pre, r.requestID)
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the completion")
	expect(t, pub[0].down, false, "up")
	expect(t, pub[0].delayed, false, "not delayed")
}

// As the completion after the first late message, but the session catches up after the
// completion and before the tick: the tick tells the flag flip once, not delayed.
func TestDelay_ACompletionAfterAFirstLateMessageThenTheSessionCatchesUpTellsNotDelayedAtTheTick(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	before := len(publicOf(f, pre))
	f.snapshotComplete(1, pre, r.requestID)
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the completion")
	expect(t, pub[0].delayed, true, "the completion tells the session late")
	told := len(publicOf(f, pre))
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second) // the session catches up before the tick
	f.m.tick()
	pub = publicOf(f, pre)[told:]
	expect(t, len(pub), 1, "public statuses at the tick")
	expect(t, pub[0].down, true, "down")
	expect(t, pub[0].delayed, false, "not delayed")
	expect(t, pub[0].cause, causeProcessingDelay, "cause")
}

// A producer down for the safety net's reset (told not delayed) has a session made late by a
// live message between ticks; the recovery completes: the cause changes to the processing
// delay, of the same public reason, so no public status is told then; the next tick tells it
// delayed.
func TestDelay_ACompletionWhileDownForTheSafetyNetResetTellsDelayedOnlyAtTheTick(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	// the net's real reset is not reached here with the session on time: the producer is put
	// down for it as the net's reset does
	f.m.markDown(f.m.byID[pre], causeSafetyNetReset)
	expect(t, f.lastStatus(pre).cause, causeSafetyNetReset, "down for the reset")
	expect(t, f.lastStatus(pre).delayed, false, "told not delayed")
	before := len(publicOf(f, pre))
	f.live(1, pre, lateBy)
	f.snapshotComplete(1, pre, r.requestID)
	expect(t, f.lastStatus(pre).cause, causeProcessingDelay, "the completion changes the cause")
	expect(t, len(publicOf(f, pre)), before, "no public status at the completion")
	f.advance(10 * time.Millisecond)
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the tick")
	expect(t, pub[0].down, true, "down")
	expect(t, pub[0].delayed, true, "delayed")
	expect(t, pub[0].cause, causeProcessingDelay, "cause")
}

// After a completion tells the session late, a status that is not public (the safety net's
// reset, of the same public reason) comes before the tick while the session is still late:
// the tick adds no public status.
func TestDelay_ANonPublicStatusAfterTheCompletionAddsNoPublicOneAtTheTick(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	before := len(publicOf(f, pre))
	f.snapshotComplete(1, pre, r.requestID)
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the completion")
	expect(t, pub[0].delayed, true, "the completion tells the session late")
	told := len(publicOf(f, pre))
	f.m.markDown(f.m.byID[pre], causeSafetyNetReset)
	expect(t, f.lastStatus(pre).public, false, "the reset's status is not public")
	f.advance(10 * time.Millisecond)
	expect(t, len(publicOf(f, pre)), told, "no public status at the tick")
}

// A producer that never had a status: a tick sees the session late, then its recovery fails
// for good (a status that is not public): the following ticks tell the client nothing.
func TestDelay_ANonPublicFirstStatusLeavesTheTicksSilentWhileTheSessionStaysLate(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond) // the tick sees the session late
	expect(t, f.m.byID[pre].delayed, true, "the tick found the session late")
	expect(t, f.m.byID[pre].told, false, "no status told yet")
	for attempt := 1; attempt <= recoveryReissues+1; attempt++ {
		f.refuse(f.lastSnapshot(pre))
		if attempt <= recoveryReissues {
			asked := len(f.snapshots(pre))
			for wait := 0; len(f.snapshots(pre)) == asked; wait++ {
				if wait > 600 {
					t.Fatal("no recovery was asked for again in ten minutes")
				}
				f.clock.advance(time.Second)
				if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
					f.alive(pre)
				}
				f.live(1, pre, lateBy)
				f.m.tick()
			}
		}
	}
	failed := f.lastStatus(pre)
	expect(t, failed.cause, causeRecoveryFailed, "the failed status")
	expect(t, failed.public, false, "not public")
	expect(t, f.m.byID[pre].told, true, "a status was told")
	told := len(f.statusesOf(pre))
	for range 3 {
		f.clock.advance(time.Second)
		f.live(1, pre, lateBy)
		f.m.tick()
	}
	expect(t, len(f.statusesOf(pre)), told, "no status at the following ticks")
	expect(t, len(publicOf(f, pre)), 0, "no public status was ever told")
}

// A session that takes nothing while alives flow is late for the flag too, from the moment
// its silence outlasts the limit: another session is late and on time again between two
// ticks, the silence reaches the limit in the same time, and the tick tells delayed at once.
func TestDelay_ASessionOnTimeAgainWhileAnotherTurnedQuietTellsDelayed(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	quietFor(f, f.m.settings.maxInactivity, 1) // session 2 takes nothing: silent for just the limit
	expect(t, f.m.byID[pre].delayed, false, "the last tick found no session late")
	before := len(publicOf(f, pre))
	f.live(1, pre, lateBy)
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second)
	f.m.tick()
	pub := publicOf(f, pre)[before:]
	expect(t, len(pub), 1, "public statuses at the tick")
	expect(t, pub[0].down, true, "down")
	expect(t, pub[0].delayed, true, "delayed")
	expect(t, pub[0].cause, causeProcessingDelay, "cause")
}
