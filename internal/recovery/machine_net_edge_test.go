package recovery

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// The check at the last acceptance of a reset of the net: a recovery the net asked for
// that started near the edge of the producer's recovery window is not followed by a
// reset, as the window moves past its start before the recovery after the reset. It
// applies only to a recovery that started before the session's checkpoint when it was
// asked for.

// upNetNeverLate is upNetWithWindow with a maximum inactivity of three hours, so that
// no session is ever late: only the stale age matters.
func upNetNeverLate(t *testing.T, minutes int) *netFeed {
	t.Helper()
	s := defaultSettings()
	s.maxInactivity = 3 * time.Hour
	f := newFeedWith(t, s, minutes)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	return &netFeed{feed: f}
}

// A session 48 minutes 40 behind in a 60 minute window has its recovery asked from its
// checkpoint, 11 minutes 20 inside the edge, 20 seconds past the net's reserve. The API
// takes 30 seconds to accept the last, and the session consumes meanwhile: the recovery
// that started at the checkpoint covers what came after it, so the window moving past
// that start costs duplicates at most, and the reset is made.
func TestNet_RecoveryFromTheCheckpointIsNotCancelledForTheWindowMovingWhileTheApiAnswers(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.runFor(70 * time.Minute)
	f.freshLive()
	age := 48*time.Minute + 40*time.Second
	before := f.calls()
	f.stale(1, age, 5*time.Minute, f.untilAsked(before))
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(preReq)
	f.stale(1, age, 30*time.Second, func() bool { return false }) // the session keeps consuming
	f.accept(liveReq)
	expectSessions(t, f.resetSessions(), []int{1}, "resets")
	expect(t, f.m.counters.resetRequestsFailed, 0, "net requests failed")
	expect(t, f.logCount("starts so near the edge"), 0, "warnings of the start")
}

// 48 minutes 30 behind, 30 seconds past the net's reserve, and 20 seconds to accept.
func TestNet_RecoveryFromTheCheckpointIsNotCancelledAtFortyEightThirty(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.runFor(70 * time.Minute)
	f.freshLive()
	age := 48*time.Minute + 30*time.Second
	before := f.calls()
	f.stale(1, age, 5*time.Minute, f.untilAsked(before))
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(preReq)
	f.stale(1, age, 20*time.Second, func() bool { return false })
	f.accept(liveReq)
	expectSessions(t, f.resetSessions(), []int{1}, "resets")
}

// runForHearing is runFor with a message of each recovery's snapshot every ten seconds:
// the recoveries are heard, so that their deadline for the snapshot_complete does not pass.
func (n *netFeed) runForHearing(d time.Duration, requests ...snapshotRequest) {
	for range int(d / (10 * time.Second)) {
		n.clock.advance(10 * time.Second)
		n.aliveBoth()
		n.freshLive() // the session takes the live producer's messages on time
		for _, r := range requests {
			n.processed(1, r.producerID, n.now(), r.requestID)
		}
		n.m.tick()
	}
}

// askedAtTheEdge sets a client rewind, asks, and accepts the last recovery after the
// delay, counting inside from the window's edge as it stands at the acceptance: the net
// asked 60 seconds after the first stale sample.
func askedAtTheEdge(t *testing.T, inside, delay time.Duration) *netFeed {
	t.Helper()
	f := upNetNeverLate(t, 60)
	f.runFor(70 * time.Minute)
	f.freshLive()
	f.processed(1, pre, f.now().Add(-30*time.Minute), 0) // a checkpoint later than the rewind
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	// the producer's now at the acceptance, less the window, plus the distance
	rewind := pn.Add(60*time.Second + delay - 60*time.Minute + inside)
	f.m.rewind(pre, rewind, f.stamp())
	before := f.calls()
	secs := f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	expect(t, secs, 60, "seconds to the request")
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	expectTime(t, preReq.after, rewind, "the recovery starts at the rewind")
	f.accept(preReq)
	f.runForHearing(delay, preReq, liveReq)
	f.accept(liveReq)
	return f
}

// The window's edge is read at the last acceptance, not when the recovery was asked
// for: a rewind 15 minutes inside the edge then is 9 minutes inside it six minutes
// later, and the reset is not made, and the net waits, as for every cancellation.
func TestNet_WindowEdgeIsReadAtTheLastAcceptanceNotAtTheRequest(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.runFor(70 * time.Minute)
	f.freshLive()
	f.processed(1, pre, f.now().Add(-30*time.Minute), 0) // a checkpoint later than the rewind
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	rewind := pn.Add(60*time.Second - 45*time.Minute) // 15 minutes inside the edge at the request
	f.m.rewind(pre, rewind, f.stamp())
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	expectTime(t, preReq.after, rewind, "the recovery starts at the rewind")
	f.accept(preReq)
	f.runForHearing(6*time.Minute, preReq, liveReq)
	f.accept(liveReq)
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("starts so near the edge of the producer's recovery window"), 1, "warnings of the start")
	expect(t, f.m.session(sid(1)).pending == nil, true, "a reset pending")
	expect(t, f.m.counters.resetRequestsFailed, 1, "net requests failed")
	expect(t, f.logCount("WARN The safety net did not reset session"), 1, "warnings of the reset not made")
	// the net waits as after every cancellation: a minute after the first
	expect(t, f.m.session(sid(1)).nextResetAt, f.m.mono()+backoff(firstResetBackoff, 1), "the net's backoff")
	for _, c := range f.out.statuses {
		if c.cause == causeSafetyNetReset {
			t.Fatal("the net took a producer down")
		}
	}
	for _, l := range f.m.session(sid(1)).lanes {
		expect(t, l.gap == nil, true, "a gap of the net's")
	}
	expect(t, f.lagging(1), false, "the session lags")
}

// The reserve to the edge, the net's ten minutes and windowEdgeMargin, by the millisecond:
// a rewind 10 minutes inside the edge is cancelled, one a millisecond short of 11 as well,
// one exactly 11 and one a millisecond past it are reset.
func TestNet_RewindAtTheMarginToTheMillisecond(t *testing.T) {
	for _, c := range []struct {
		name   string
		inside time.Duration
		reset  bool
	}{
		{"ten minutes", 10 * time.Minute, false},
		{"a millisecond short", 11*time.Minute - time.Millisecond, false},
		{"exactly the margin", 11 * time.Minute, true},
		{"a millisecond past", 11*time.Minute + time.Millisecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := askedAtTheEdge(t, c.inside, 0)
			if c.reset {
				expectSessions(t, f.resetSessions(), []int{1}, "resets")
				expect(t, f.m.counters.resetRequestsFailed, 0, "net requests failed")
				return
			}
			expect(t, len(f.out.resets), 0, "resets")
			expect(t, f.logCount("starts so near the edge of the producer's recovery window"), 1, "warnings of the start")
		})
	}
}

// The warning names what started the recovery before the checkpoint: a client's rewind.
func TestNet_WarningNamesTheRewindThatStartedTheRecoveryBeforeTheCheckpoint(t *testing.T) {
	f := askedAtTheEdge(t, 9*time.Minute, 0)
	expect(t, f.logCount("(a client's rewind) that a recovery after the reset"), 1, "warning for a rewind")
}

// With no rewind, a recovery the net asks for from where the session was first late
// says so, and a recovery that starts at the checkpoint says nothing of the kind.
func TestNet_RecoveryRecordsWhyItStartedBeforeTheCheckpoint(t *testing.T) {
	f := &netFeed{feed: upWith(t, all)}
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, lateBy)
	f.advance(10 * time.Millisecond)
	lateFor(f.feed, 40*time.Second)
	before := f.calls()
	f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before))
	why, ok := f.m.byID[pre].active.earlier[sid(1)]
	expect(t, ok, true, "the recovery started before the checkpoint")
	expect(t, why, "where the session was first found late", "why")
	_, ok = f.m.byID[live].active.earlier[sid(1)]
	expect(t, ok, false, "a recovery from the checkpoint")
}

// A rewind older than the window has the net's recovery start windowEdgeMargin after the
// window's start; the check at the last acceptance judges it where the window's start
// placed it, without the margin, so the margin makes the check no less cautious. The
// session is 20 minutes behind, and for 75 seconds before the last acceptance every alive
// of the prematch producer arrives twelve minutes late, so the latest clock the alives of
// the last minute show moves the window's edge back by that much, less the time gone by:
// the recovery's start without the margin lies less than the eleven minutes of the net's
// reserve to the edge inside the window, and the reset is not made. Judged with the margin,
// it would lie past them, and it would be.
func TestNet_WindowEdgeCheckJudgesAClampedRecoveryWithoutTheEdgeMargin(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.runFor(70 * time.Minute)
	f.freshLive()
	f.processed(1, pre, f.now().Add(-30*time.Minute), 0) // a checkpoint later than the rewind
	f.m.rewind(pre, f.now().Add(-90*time.Minute), f.stamp())
	before := f.calls()
	f.stale(1, 20*time.Minute, 5*time.Minute, f.untilAsked(before))
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	low := f.m.byID[pre].earliestNow(f.clock.Now()).Add(-time.Hour)
	expectTime(t, preReq.after, low.Add(windowEdgeMargin), "the recovery starts after the window's start by the margin")
	expectTime(t, f.m.byID[pre].active.netAfter, low, "the start the net judges")
	f.accept(preReq)
	f.preSkew = 12 * time.Minute // every alive of the minute delayed, and the on-time ones gone
	f.stale(1, 20*time.Minute, 75*time.Second, func() bool { return false })
	tr := f.m.byID[pre]
	start, _ := f.m.windowStart(tr)
	expect(t, tr.active.netAfter.Before(start.Add(resetReserve(tr))), true, "the start the net judges lies inside the reserve")
	expect(t, tr.active.after.Before(start.Add(resetReserve(tr))), false, "the start with the margin lies past it")
	f.accept(liveReq)
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("starts so near the edge of the producer's recovery window"), 1, "warnings of the start")
}

// A client's rewind 20 seconds inside the window's start, and then a lane found late since
// before the window, its checkpoint well inside: the net's recovery is clamped to the window's
// start for the late start and goes windowEdgeMargin after it, past the rewind, so the rewind
// accounts for its start before the checkpoint as much as the late start does. The check at
// the last acceptance looks at it as at any rewind: the reset would drop the rewind's replay
// on the old queue, and the follow-up starts at a window that has moved past the rewind. The
// reset is not made, and the warning names the rewind. (A rewind later than the lane's late
// start is ignored, as later than the producer's point; the late start is set after it.)
func TestNet_RewindInsideTheEdgeMarginOfALateStartsRecoveryIsCheckedAtTheWindowEdge(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	l := f.m.session(sid(1)).lane(pre)
	edge, _ := f.m.windowStart(f.m.byID[pre])
	// the window's start at the request, 61 seconds on, and 20 seconds inside it
	rewind := edge.Add(61*time.Second + 20*time.Second)
	f.m.rewind(pre, rewind, f.stamp())
	expect(t, f.m.byID[pre].rewind != nil, true, "the rewind pending")
	l.lateSet, l.lateFrom, l.genuine = true, edge.Add(-10*time.Minute), true
	before := f.calls()
	expect(t, f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)), 61, "seconds to the request")
	a := f.m.byID[pre].active
	expect(t, a.netAfter.Before(rewind), true, "the start the net judges lies before the rewind")
	expect(t, a.after.Before(rewind), false, "the recovery's start lies at or after the rewind")
	expect(t, a.after.Before(l.checkpoint), true, "the recovery starts before the checkpoint")
	f.accept(f.lastSnapshot(pre))
	f.accept(f.lastSnapshot(live))
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("starts so near the edge of the producer's recovery window"), 1, "warnings of the start")
	expect(t, f.logCount("(a client's rewind) that a recovery after the reset"), 1, "warnings naming the rewind")
}

// The check at the last acceptance reads the window's start on the latest clock the alives
// of the last minute show (windowStart, latestNow), not on the earliest (earliestNow) nor on
// the last alive's: a rewind 12 minutes inside the window's edge, and an alive on time, one
// stamped five minutes ahead and another on time, the last, before the last acceptance. By
// the earliest reading, or the last alive's, the rewind lies past the eleven minutes of the
// net's reserve, and the reset would be made; by the latest, it lies seven minutes inside
// the edge, and the reset is not made.
func TestNet_WindowEdgeCheckReadsTheLatestClockOfTheMinuteNotTheEarliest(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.runFor(70 * time.Minute)
	f.freshLive()
	f.processed(1, pre, f.now().Add(-30*time.Minute), 0) // a checkpoint later than the rewind
	pn := f.m.byID[pre].producerNow(f.clock.Now())
	rewind := pn.Add(60*time.Second - 60*time.Minute + 12*time.Minute) // 12 minutes inside at the request
	f.m.rewind(pre, rewind, f.stamp())
	before := f.calls()
	expect(t, f.stale(1, oldAge, 5*time.Minute, f.untilAsked(before)), 60, "seconds to the request")
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	expectTime(t, preReq.after, rewind, "the recovery starts at the rewind")
	f.accept(preReq)
	f.clock.advance(time.Second)
	f.aliveBoth()
	f.clock.advance(time.Second)
	f.aliveOffBy(pre, 5*time.Minute, true)
	f.clock.advance(time.Second)
	f.aliveBoth()
	tr := f.m.byID[pre]
	margin := resetReserve(tr)
	expect(t, rewind.Before(tr.earliestNow(f.clock.Now()).Add(-time.Hour+margin)), false, "the rewind lies past the margin by the earliest reading")
	expect(t, rewind.Before(tr.producerNow(f.clock.Now()).Add(-time.Hour+margin)), false, "the rewind lies past the margin by the last alive's")
	expect(t, rewind.Before(tr.latestNow(f.clock.Now()).Add(-time.Hour+margin)), true, "the rewind lies inside the margin by the latest reading")
	f.accept(liveReq)
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("starts so near the edge of the producer's recovery window"), 1, "warnings of the start")
}

// setWindow gives the producer a stateful recovery window of its own, in the catalog and
// on its track.
func (n *netFeed) setWindow(p, minutes int) {
	for i, pr := range n.cat.list {
		if fp, ok := pr.(fakeProducer); ok && fp.id == p {
			fp.window = minutes
			n.cat.list[i] = fp
			n.m.byID[p].producer = fp
		}
	}
}

// staleWithLiveAged is, second by second, session 1 taking a prematch message oldAge old
// and a live one liveAge old, with both producers' alives every ten seconds, until a
// request goes out or the limit passes: whether one went out.
func (n *netFeed) staleWithLiveAged(liveAge, limit time.Duration) bool {
	before := n.calls()
	for second := 1; second <= int(limit/time.Second) && n.calls() == before; second++ {
		n.clock.advance(time.Second)
		if second%10 == 0 {
			n.aliveBoth()
		}
		n.processed(1, pre, n.now().Add(-oldAge), 0)
		n.processed(1, live, n.now().Add(-liveAge), 0)
		n.m.tick()
	}
	return n.calls() > before
}

// A sibling producer with a window of one minute, on time, whose backlog in the session
// began 20 seconds ago, as the prematch producer starts the net. The net reserves its own
// margin, half the window, for the window moving on before the recovery after the reset, and
// the edge margin, a quarter of it, since that recovery, once the window has passed its start,
// is asked for from the window's start plus that: 45 seconds, so a backlog must have begun
// within the last 15 seconds. This one began before: the net refuses it, and the session
// lags.
func TestNet_SiblingWithAOneMinuteWindowIsNotResetForABacklogTheEdgeMarginWouldSkip(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.setWindow(live, 1)
	f.runFor(10 * time.Minute)
	if f.staleWithLiveAged(20*time.Second, 3*time.Minute) {
		f.accept(f.lastSnapshot(pre))
		f.accept(f.lastSnapshot(live))
	}
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.lagging(1), true, "the session lags")
	expect(t, f.logCount(notResetOutsideWindow), 1, "warnings of the net not resetting it")
}

// The same sibling, its backlog begun ten seconds ago, inside the last quarter of its window
// of one minute: the reserve of 45 seconds passes it, and the reset is made. (With an edge
// margin of a full minute the reserve, a minute and a half, would pass no backlog of a
// window of a minute.)
func TestNet_SiblingWithAOneMinuteWindowIsResetForABacklogInsideTheLastQuarterOfIt(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.setWindow(live, 1)
	f.runFor(10 * time.Minute)
	expect(t, f.staleWithLiveAged(10*time.Second, 3*time.Minute), true, "the net asked")
	f.accept(f.lastSnapshot(pre))
	f.accept(f.lastSnapshot(live))
	expectSessions(t, f.resetSessions(), []int{1}, "resets")
	expect(t, f.logCount(notResetOutsideWindow), 0, "warnings of the net not resetting it")
	expect(t, resetReserve(f.m.byID[live]), 45*time.Second, "the reserve")
}

// A sibling producer with a window of two minutes, its backlog in the session fresh when
// the prematch producer starts the net, and 59.9 seconds old once the last recovery is
// accepted: the net's own margin (half the window, a minute) passes it, but not the reserve,
// which keeps the edge margin, a quarter of the window, clear past it, as a recovery after
// the reset whose start the window has passed goes there, past what the reset drops. The
// reserve, a minute and a half, passes the fresh backlog at the net's start, and refuses it
// at the last acceptance.
func TestNet_SiblingWithATwoMinuteWindowIsNotResetForABacklogTheEdgeMarginWouldSkip(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.setWindow(live, 2)
	f.runFor(10 * time.Minute)
	expect(t, f.staleWithLiveAged(0, 3*time.Minute), true, "the net asked")
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(preReq)
	f.runFor(50 * time.Second) // the session takes nothing of the live producer meanwhile
	f.clock.advance(9900 * time.Millisecond)
	f.accept(liveReq)
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("backlog of producer 2 reaches back past the producer's recovery window of 2 minutes"), 1, "warnings of the reset not made")
}

// A sibling producer with a window of three minutes, alives on time, and its last alive
// before the last acceptance delayed in transit by 40 seconds: the session's backlog of it
// began 75 seconds before. By the last alive's clock the window's start lies 40 seconds
// early, and the backlog 10 seconds past the reserve of two minutes and a quarter; once that
// alive has left the minute, alives on time place the window's start where it is, and the
// backlog inside the reserve, less far from the window's edge than the net keeps for a
// recovery after the reset. The net reads the latest clock the alives
// of the last minute show (latestNow), on time: the backlog lies 30 seconds inside the
// reserve, and the reset is not made.
func TestNet_DelayedLastAliveOfAThreeMinuteWindowMakesNoResetTheOnTimeAlivesRefuse(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.setWindow(live, 3)
	f.runFor(10 * time.Minute)
	expect(t, f.staleWithLiveAged(0, 3*time.Minute), true, "the net asked")
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(preReq)
	f.runFor(60 * time.Second) // alives on time; the session takes nothing of the live producer
	f.clock.advance(14 * time.Second)
	f.aliveOffBy(live, -40*time.Second, true)
	f.clock.advance(time.Second)
	s := f.m.session(sid(1))
	tr := f.m.byID[live]
	drop := f.m.dropStart(s, s.lane(live))
	expect(t, f.now().Sub(drop), 75*time.Second, "the backlog's age")
	reserve := resetReserve(tr)
	expect(t, reserve, 135*time.Second, "the reserve")
	expect(t, drop.Before(tr.producerNow(f.clock.Now()).Add(-3*time.Minute+reserve)), false, "the backlog lies past the reserve by the last alive's clock")
	expect(t, drop.Before(tr.latestNow(f.clock.Now()).Add(-3*time.Minute+reserve)), true, "the backlog lies inside the reserve by the latest clock")
	f.accept(liveReq)
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("backlog of producer 2 reaches back past the producer's recovery window of 3 minutes"), 1, "warnings of the reset not made")
}

// The same with a window of three minutes: the reserve is a minute and a half plus 45
// seconds, so a fresh backlog passes the net's start, and one 59.9 seconds old at the last
// acceptance, inside the net's own margin of a minute and a half, does not.
func TestNet_SiblingWithAThreeMinuteWindowIsNotResetAtTheLastAcceptanceForABacklogTheEdgeMarginWouldSkip(t *testing.T) {
	f := upNetNeverLate(t, 60)
	f.setWindow(live, 3)
	f.runFor(10 * time.Minute)
	expect(t, f.staleWithLiveAged(0, 3*time.Minute), true, "the net asked")
	preReq, liveReq := f.lastSnapshot(pre), f.lastSnapshot(live)
	f.accept(preReq)
	f.runFor(50 * time.Second) // the session takes nothing of the live producer meanwhile
	f.clock.advance(9900 * time.Millisecond)
	f.accept(liveReq)
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("The safety net did not reset session 00000000-0000-0000-0000-000000000001: its backlog of producer 2 reaches back past the producer's recovery window of 3 minutes"), 1, "warnings of the reset not made")
}

// A client's rewind one second after where the net's recovery starts, one minute inside the
// window's start, clamped so for the session's older late start: the recovery replays the
// rewind before the session's checkpoint, so the rewind accounts for its early start as much
// as the late start does, and the check at the last acceptance looks at it. The reset is not
// made: it would drop the rewind's replay on the old queue, and the follow-up starts at a
// window that has moved past the rewind.
func TestNet_RewindAfterTheRecoverysStartButBeforeTheCheckpointIsCheckedAtTheWindowEdge(t *testing.T) {
	f := upNetWithWindow(t, 60)
	f.runFor(40 * time.Minute)
	l := f.m.session(sid(1)).lane(pre)
	edge, _ := f.m.windowStart(f.m.byID[pre])
	// the window's start at the request, 61 seconds on, plus the edge margin and a second
	rewind := edge.Add(61*time.Second + windowEdgeMargin + time.Second)
	f.m.rewind(pre, rewind, f.stamp())
	expect(t, f.m.byID[pre].rewind != nil, true, "the rewind pending")
	l.lateSet, l.lateFrom, l.genuine = true, edge.Add(-10*time.Minute), true
	before := f.calls()
	expect(t, f.stale(1, oldAge, 3*time.Minute, f.untilAsked(before)), 61, "seconds to the request")
	a := f.m.byID[pre].active
	expect(t, a.after.Before(rewind), true, "the recovery's start lies before the rewind")
	expect(t, rewind.Before(l.checkpoint), true, "the rewind lies before the checkpoint")
	expect(t, a.earlier[sid(1)], "a client's rewind", "why the recovery started before the checkpoint")
	f.accept(f.lastSnapshot(pre))
	f.accept(f.lastSnapshot(live))
	expect(t, len(f.out.resets), 0, "resets")
	expect(t, f.logCount("(a client's rewind) that a recovery after the reset"), 1, "warnings naming the rewind")
}

// The net judges a recovery's start without the edge margin (netAfter), wherever it asks
// why a recovery starts before a session's checkpoint: a checkpoint between that start and
// the margin after it lies after the start the net judges, so the recovery starts before it,
// for an earlier gap of the producer; and the session's late start between them, kept or
// taken into its gap, does not account for that start, which lies before it. A late start at
// the start the net judges does.
func TestNet_EarlierThanCheckpointsJudgesTheStartWithoutTheEdgeMargin(t *testing.T) {
	f := upWith(t, all)
	tr, l := f.m.byID[pre], f.m.session(sid(1)).lane(pre)
	judged := f.now().Add(-time.Hour)
	inside := judged.Add(windowEdgeMargin / 2)
	a := &active{after: judged.Add(windowEdgeMargin), netAfter: judged, awaited: map[uuid.UUID]bool{sid(1): true}}
	why := func() string {
		t.Helper()
		got, ok := f.m.earlierThanCheckpoints(tr, a)[sid(1)]
		if !ok {
			t.Fatalf("the recovery is not taken as starting before the session's checkpoint")
		}
		return got
	}

	l.checkpoint = inside
	expect(t, why(), "an earlier gap of the producer", "a checkpoint inside the margin")

	l.checkpoint = judged.Add(2 * windowEdgeMargin)
	l.lateSet, l.lateFrom = true, inside
	expect(t, why(), "an earlier gap of the producer", "a late start inside the margin")
	l.lateFrom = judged
	expect(t, why(), whyFirstFoundLate, "a late start at the start the net judges")

	l.lateSet, l.lateFrom = false, time.Time{}
	l.gap = &gap{from: inside, fromLate: true, lateFrom: inside}
	expect(t, why(), "an earlier gap of the producer", "a gap of a late start inside the margin")
	l.gap.from, l.gap.lateFrom = judged, judged
	expect(t, why(), whyFirstFoundLate, "a gap of a late start at the start the net judges")
}
