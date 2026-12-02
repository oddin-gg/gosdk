package recovery

import (
	"fmt"
	"testing"
	"time"
)

// A late delivery is excused only for the part of its wait the session spent on replayed
// messages, of any producer and any request: what the session took, in the order it took
// it, decides, never a request's life. A start is a possible one at once, the earliest kept;
// genuine once any delivery of the spell waited too long with the replay time taken out,
// and that is never taken back. A start that is not genuine is dropped once the lane is on
// time again.

// lateAfterReplay is a feed whose session spent replayed of the last lateBy on an event
// recovery's replay of the live producer, and then takes a prematch message lateBy old. The
// clock does not tick meanwhile: the delivery is all that is judged, not the quiet lane.
func lateAfterReplay(t *testing.T, replayed time.Duration) (*feed, *lane) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.live(1, pre, 0)
	waitUnticked(f, lateBy-replayed)
	for range int(replayed / time.Second) {
		f.processed(1, live, f.now().Add(-time.Hour), id)
		f.clock.advance(time.Second)
	}
	f.alive(pre)
	f.alive(live)
	f.live(1, pre, lateBy)
	return f, laneOf(f, 1, pre)
}

// waitUnticked moves the clock on with no tick, and has both producers send an alive at its
// end, so that the clock offset is fresh: nothing is judged meanwhile.
func waitUnticked(f *feed, d time.Duration) {
	f.clock.advance(d)
	f.alive(pre)
	f.alive(live)
}

func TestReplay_LateDeliveryIsExcusedOnlyForTheReplayTimeInItsWait(t *testing.T) {
	for _, c := range []struct {
		replayed time.Duration
		genuine  bool
	}{
		{replayed: 10 * time.Second, genuine: false}, // 25 s less 10 s is within the limit
		{replayed: 3 * time.Second, genuine: true},   // 25 s less 3 s is not
		{replayed: time.Second, genuine: true},       // one replayed message excuses no more than its time
	} {
		t.Run(fmt.Sprintf("replayed %s", c.replayed), func(t *testing.T) {
			f, l := lateAfterReplay(t, c.replayed)
			expect(t, l.lateSet, true, "a possible start")
			expect(t, l.genuine, c.genuine, "genuine")
			before := len(f.snapshots(pre))
			f.advance(time.Second)
			f.live(1, pre, time.Second)
			f.advance(10 * time.Millisecond)
			want := before
			if c.genuine {
				want++
			}
			expectCalls(t, f, pre, want, "once on time")
		})
	}
}

// Messages carrying a request id the machine never asked for, another client's replay on a
// shared feed, are replay traffic as the machine's own are.
func TestReplay_ReplayOfARequestTheMachineNeverAskedForExcusesAsAnyReplay(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	takeReplay(f, 1, live, 9999, lateBy)
	f.live(1, pre, lateBy)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && !l.genuine, true, "a start, not genuine")
}

// A genuine start stays genuine: a later delivery of the spell that the replay excuses takes
// nothing back, and the lane asks from its earliest start once on time.
func TestReplay_GenuineIsNotTakenBackByAnExcusedDelivery(t *testing.T) {
	f, from := lateLane(t) // genuine: nothing replayed before it
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	takeReplay(f, 1, live, id, lateBy)
	f.live(1, pre, lateBy) // excused
	l := laneOf(f, 1, pre)
	expect(t, l.genuine, true, "still genuine")
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expectTime(t, f.lastSnapshot(pre).after, from, "the recovery starts at the earliest start")
}

// The earliest start is kept, whatever proved the spell genuine: a delivery the replay
// excused set it, a later one that waited behind nothing replayed made it genuine.
func TestReplay_EarliestStartIsKeptWhicheverDeliveryWasGenuine(t *testing.T) {
	f, l := lateAfterReplay(t, 10*time.Second)
	first := l.lateFrom
	expect(t, l.genuine, false, "excused")
	quietFor(f, 15*time.Second)
	f.alive(pre)
	f.live(1, pre, 40*time.Second) // 10 s of its wait were replay, 30 s were not
	expect(t, l.genuine, true, "genuine")
	expectTime(t, l.lateFrom, first, "the earliest start")
}

// A start that is not genuine is dropped when the lane is on time and a recovery goes out
// for another reason: that recovery starts at its own gap, not at the start.
func TestReplay_StartThatIsNotGenuineIsDroppedWhenARecoveryGoesOutForAnotherReason(t *testing.T) {
	f, l := lateAfterReplay(t, 10*time.Second)
	expect(t, l.lateSet && !l.genuine, true, "a start, not genuine")
	from := l.lateFrom
	f.clock.advance(time.Second)
	f.live(1, pre, time.Second) // on time, no tick yet
	f.unsubscribed(pre)         // a recovery for another reason
	expect(t, l.lateSet, false, "dropped")
	expect(t, l.gap == nil || !l.gap.fromLate, true, "no delay gap")
	expect(t, f.lastSnapshot(pre).after.After(from), true, "the recovery starts at its own gap")
}

// A lane that turns late again while the gap of its last genuine spell waits to be asked
// for takes the gap back into a start that stays genuine, even when the renewed lateness is
// the replay's: once on time it asks for that gap.
func TestReplay_DelayGapTakenBackStaysGenuine(t *testing.T) {
	f, from := lateLane(t)
	tr := f.m.byID[pre]
	tr.retryAt = f.m.mono() + time.Hour // the request waits for its backoff
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.gap != nil && l.gap.onlyLate, true, "an unasked gap of the lane's lateness")
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	takeReplay(f, 1, live, id, lateBy)
	f.live(1, pre, lateBy) // late behind a replay
	expect(t, l.gap == nil && l.lateSet, true, "the gap is taken back")
	expect(t, l.genuine, true, "genuine: it was the gap of a genuine spell")
	tr.retryAt = 0
	before := len(f.snapshots(pre))
	f.advance(time.Second)
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expectCalls(t, f, pre, before+1, "asked once on time")
	expectTime(t, f.lastSnapshot(pre).after, from, "from the earliest start")
}

// The genuine flag goes with the start into the gap: a spell after it that the replay
// explains asks for nothing.
func TestReplay_GenuineGoesWithTheStartIntoTheGap(t *testing.T) {
	for _, how := range []string{"on time again", "lost channel"} {
		t.Run(how, func(t *testing.T) {
			f, _ := lateLane(t)
			l := laneOf(f, 1, pre)
			if how == "on time again" {
				f.advance(time.Second)
				f.live(1, pre, time.Second)
				f.advance(10 * time.Millisecond)
			} else {
				f.lost(1)
				f.reopened(1)
				f.alive(pre)
			}
			expect(t, l.lateSet || l.genuine, false, "the start went into the gap")
			f.complete(f.lastSnapshot(pre), 1)
			f.runWithAlives(2 * time.Minute)
			f.live(1, pre, 0)
			id := f.recoverEvent(live)
			f.acceptEvent(id)
			takeReplay(f, 1, live, id, lateBy)
			f.live(1, pre, lateBy) // excused
			expect(t, l.lateSet && !l.genuine, true, "a start, not genuine")
			before := len(f.snapshots(pre))
			f.advance(time.Second)
			f.live(1, pre, time.Second)
			f.runWithAlives(2 * time.Minute)
			expectCalls(t, f, pre, before, "nothing asked")
		})
	}
}

// ---- the quiet lane

// A lane that takes nothing while a request is awaited, or after one that delivered
// nothing, is a quiet lane like any: a request excuses no silence, and neither does the end
// of a recovery that replayed nothing.
func TestReplay_RequestThatDeliversNothingHidesNoQuietSpell(t *testing.T) {
	for _, how := range []string{"awaited", "refused", "completed empty"} {
		t.Run(how, func(t *testing.T) {
			f := upWith(t, all)
			f.runWithAlives(30 * time.Second)
			f.live(1, pre, 0)
			start := laneOf(f, 1, pre).checkpoint
			id := f.recoverEvent(live)
			quietFor(f, 10*time.Second)
			switch how {
			case "refused":
				f.refuseEvent(id)
			case "completed empty":
				f.acceptEvent(id)
				f.snapshotComplete(1, live, id) // its marker, and no message
			}
			quietFor(f, 12*time.Second)
			l := laneOf(f, 1, pre)
			expect(t, l.lateSet && l.genuine, true, "a genuine start")
			expectTime(t, l.lateFrom, start, "the checkpoint at its last take")
		})
	}
}

// The start of a quiet lane is the checkpoint it had at its last take: a completion of its
// producer since, with nothing of its replay taken, moved the checkpoint past what the
// queue may have dropped.
func TestReplay_QuietLaneStartsAtTheCheckpointOfItsLastTake(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	start := laneOf(f, 1, pre).checkpoint
	f.live(1, live, 0) // settled past the lane's last take: no jump is needed for a delivery
	f.clock.advance(2 * time.Second)
	f.alive(pre)
	f.unsubscribed(pre)
	r := f.lastSnapshot(pre)
	f.clock.advance(5 * time.Second)
	f.complete(r, 1) // empty: its marker only
	l := laneOf(f, 1, pre)
	expect(t, l.checkpoint.After(start), true, "the completion moved the checkpoint")
	quietFor(f, 17*time.Second)
	expect(t, l.lateSet, true, "a start")
	expectTime(t, l.lateFrom, start, "the checkpoint at its last take")
}

// The replayed message the session took last, with no take after it known, has had the
// session since it was taken: its time counts toward a quiet lane's silence too
// (replayTime.until), maxReplaySpan at most. A lane quiet just past the limit, a second of
// that its session's one replayed message, is not genuinely late, and once on time it asks
// for nothing.
func TestReplay_ReplayedMessageTakenLastCountsTowardAQuietLanesSilence(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.live(1, pre, 0)
	f.clock.advance(10 * time.Millisecond)
	f.processed(1, live, f.now().Add(-time.Hour), id) // nothing taken after it
	// quiet at the last tick, 10 ms past the limit
	quietFor(f, maxInactivityOf(f))
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && !l.genuine, true, "a start of the quiet lane, not genuine")
	before := len(f.snapshots(pre))
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expectCalls(t, f, pre, before, "once on time")
}

// ---- the held alive

// heldLateAlive is a session alive of the prematch producer lateBy old, taken now while a
// message the session took is not settled.
func heldLateAlive(f *feed) {
	at := f.now().Add(-lateBy)
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
}

// A late alive held behind a replayed message that is reported after it is judged with that
// message's time: with it the replay excuses the alive, without it it would not.
func TestReplay_HeldAliveIsJudgedWithTheReplayedMessageReportedAfterIt(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.live(1, pre, 0)
	waitUnticked(f, 19*time.Second)
	var last Stamp
	for i := range 10 { // ten replayed messages, half a second each
		last = f.stamp()
		if i < 9 {
			f.m.processed(sid(1), f.gen(1), live, last.Wall(), last.Wall(), last, id)
		}
		f.clock.advance(500 * time.Millisecond)
	}
	f.alive(pre)
	at := f.now().Add(-24800 * time.Millisecond) // 5 s of its wait were replay, 4 s reported yet
	f.m.sessionAlive(sid(1), f.gen(1), pre, at, at, f.stamp(), true, true)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, false, "not judged while held")
	f.m.processed(sid(1), f.gen(1), live, last.Wall(), last.Wall(), last, id) // the last one settles
	f.clock.advance(10 * time.Millisecond)
	f.sessionAlive(1, live) // something taken after the alive, not held
	expect(t, l.lateSet && !l.genuine, true, "judged with the replay: a start, not genuine")
}

// One replayed message counts for maxReplaySpan at most: a session that takes one and then
// nothing the machine hears of (a disabled producer's deliveries, a stall, a lost queue) is
// not replaying, and the lateness after it is genuine.
func TestReplay_OneReplayedMessageCountsNoMoreThanItsBound(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		t.Run(fmt.Sprintf("quiet lane %v", quiet), func(t *testing.T) {
			f := upWith(t, all)
			f.runWithAlives(30 * time.Second)
			id := f.recoverEvent(live)
			f.acceptEvent(id)
			f.live(1, pre, 0)
			f.processed(1, live, f.now().Add(-time.Hour), id)
			l := laneOf(f, 1, pre)
			if quiet {
				quietFor(f, 30*time.Second) // the session takes nothing more
				expect(t, l.lateSet && l.genuine, true, "the silence is genuine")
				return
			}
			waitUnticked(f, 30*time.Second) // nothing the machine hears of
			f.live(1, pre, 30*time.Second)
			expect(t, l.lateSet && l.genuine, true, "genuine: one replayed message explains a second")
		})
	}
}

// At most maxHeld late alives wait for their judgement; beyond, the oldest is judged at once.
func TestReplay_HeldAlivesBeyondTheBoundAreJudgedAtOnce(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	l := laneOf(f, 1, pre)
	for i := range maxHeld + 1 {
		f.clock.advance(time.Second)
		f.alive(pre)
		heldLateAlive(f)
		expect(t, l.lateSet, i == maxHeld, fmt.Sprintf("judged after %d", i+1))
		expect(t, len(l.held) <= maxHeld, true, "bounded")
	}
}

// A late alive held and not judged lowers the start a lost queue's gap opens from: the
// checkpoint the lane had when it took the alive, though a completion moved it since.
func TestReplay_HeldAliveNotJudgedIsAStartForALostQueue(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	start := laneOf(f, 1, pre).checkpoint
	f.clock.advance(time.Second)
	f.alive(pre)
	heldLateAlive(f)
	f.unsubscribed(pre)
	f.clock.advance(time.Second)
	f.complete(f.lastSnapshot(pre), 1)
	l := laneOf(f, 1, pre)
	expect(t, l.checkpoint.After(start), true, "the completion moved the checkpoint")
	expect(t, l.lateSet, false, "the alive is not judged yet")
	f.lost(1)
	expectTime(t, l.gap.from, start, "the gap starts before the held alive")
}

// A late alive held and not judged yet is a start of the lane as far back as it may be
// (lane.start): the resume point published goes back to the checkpoint the lane had when the
// alive was taken, though a completion has moved the checkpoint past it since.
func TestReplay_HeldAliveNotJudgedTakesTheResumePointBack(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	start := laneOf(f, 1, pre).checkpoint
	f.clock.advance(time.Second)
	f.alive(pre)
	heldLateAlive(f)
	f.unsubscribed(pre)
	f.clock.advance(time.Second)
	f.complete(f.lastSnapshot(pre), 1)
	l := laneOf(f, 1, pre)
	expect(t, l.checkpoint.After(start), true, "the completion moved the checkpoint")
	expect(t, l.lateSet, false, "the alive is not judged yet")
	got, _ := f.resume(pre)
	expectTime(t, got, start, "the resume point")
}

// ---- the end of a replayed message's time

// A marker the machine hears of before the replayed message taken ahead of it ends that
// message's time: the session took it next.
func TestReplay_MarkerHeardFirstEndsTheTimeOfTheReplayedMessageBeforeIt(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	waitUnticked(f, 4*time.Second)
	replayed := f.stamp()
	f.clock.advance(300 * time.Millisecond)
	f.snapshotComplete(1, live, id) // taken a second after the replayed message, handled first
	f.m.processed(sid(1), f.gen(1), live, replayed.Wall(), replayed.Wall(), replayed, id)
	waitUnticked(f, 19*time.Second)
	f.live(1, pre, 20500*time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "its boundary leaves 0.3 s of replay, which excuses no 20.5 s wait; the one-second bound alone would")
}

// So does an alive held, taken after the replayed message and heard of first.
func TestReplay_HeldAliveHeardFirstEndsTheTimeOfTheReplayedMessageBeforeIt(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	waitUnticked(f, 4*time.Second)
	replayed := f.stamp()
	f.clock.advance(300 * time.Millisecond)
	f.m.sessionAlive(sid(1), f.gen(1), live, f.now(), f.now(), f.stamp(), true, true) // held, on time
	f.m.processed(sid(1), f.gen(1), live, replayed.Wall(), replayed.Wall(), replayed, id)
	waitUnticked(f, 19*time.Second)
	f.live(1, pre, 20500*time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "its boundary leaves 0.3 s of replay, which excuses no 20.5 s wait; the one-second bound alone would")
}

// An alive not held, taken after a replayed message, ends that message's time: the session
// took it next.
func TestReplay_AliveTakenAfterAReplayedMessageEndsItsTime(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	waitUnticked(f, 4*time.Second)
	f.processed(1, live, f.now().Add(-time.Hour), id)
	f.clock.advance(300 * time.Millisecond)
	f.sessionAlive(1, live)
	waitUnticked(f, 19*time.Second)
	f.live(1, pre, 20500*time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "its boundary leaves 0.3 s of replay, which excuses no 20.5 s wait; the one-second bound alone would")
}

// Beyond replayMarks the latest marks are forgotten, and a replayed message's time ends no
// later than the earliest forgotten one: the record counts less replay, never more.
func TestReplay_ForgottenMarksCountNoMoreReplayTime(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	var replayed Stamp
	f.clock.advance(100 * time.Millisecond) // every alive held is taken after the last message
	for i := range replayMarks + 2 {
		if i == replayMarks {
			replayed = f.stamp() // taken between the last mark kept and the first forgotten
			f.clock.advance(100 * time.Millisecond)
		}
		f.m.sessionAlive(sid(1), f.gen(1), live, f.now(), f.now(), f.stamp(), true, true)
		f.clock.advance(100 * time.Millisecond)
	}
	f.m.processed(sid(1), f.gen(1), live, replayed.Wall(), replayed.Wall(), replayed, id)
	waitUnticked(f, 19*time.Second)
	f.live(1, pre, 20500*time.Millisecond)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "its time ends at the first forgotten mark, 0.1 s on; the one-second bound alone would excuse the 20.5 s wait")
}

// ---- episodes

// A replay with live messages between its own is one episode: its time is kept whole,
// however many spans it has.
func TestReplay_ReplayWithLiveMessagesBetweenItsOwnIsOneEpisode(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.live(1, pre, 0)
	for range 30 {
		f.processed(1, live, f.now().Add(-time.Hour), id)
		f.clock.advance(900 * time.Millisecond)
		f.live(1, live, 0)
		f.clock.advance(100 * time.Millisecond)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.m.tick()
	}
	s := f.m.session(sid(1))
	expect(t, len(s.replayed.episodes), 1, "one episode")
	f.live(1, pre, 30*time.Second) // 27 s of its wait were replay
	l := laneOf(f, 1, pre)
	expect(t, l.genuine, false, "excused")
}

// At most replayEpisodes episodes are kept: the oldest is forgotten, and what waited behind
// it is excused no more.
func TestReplay_EpisodesAreBounded(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	for range replayEpisodes + 3 {
		f.processed(1, live, f.now().Add(-time.Hour), id)
		f.clock.advance(2 * time.Second)
		f.live(1, live, 0)
		f.clock.advance(2 * time.Second)
	}
	expect(t, len(f.m.session(sid(1)).replayed.episodes), replayEpisodes, "episodes kept")
}

// An episode that began before a delivery's wait counts no more than the part of its replay
// that cannot lie before the wait.
func TestReplay_EpisodePartlyBeforeTheWaitCountsWhatMustLieInsideIt(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.live(1, pre, 0)
	for range 30 { // half replay, half live: 15 s of replay in 30 s
		f.processed(1, live, f.now().Add(-time.Hour), id)
		f.clock.advance(500 * time.Millisecond)
		f.live(1, live, 0)
		f.clock.advance(500 * time.Millisecond)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
	}
	quietFor(f, 15*time.Second, 1)
	f.alive(pre)
	// generated 20 s into the episode: 5 s of its replay may lie inside the wait, none is
	// sure to, and 30 s less nothing is late
	f.live(1, pre, 25*time.Second)
	expect(t, laneOf(f, 1, pre).genuine, true, "genuine")
}

// ---- what plays no part: a request's answer, its marker, its end

// A late delivery taken while an event recovery was awaited with nothing of it taken, then
// the request refused and its marker taken after the delivery: no replayed message is in
// the delivery's wait, and the lane recovers once on time.
func TestReplay_MarkerOfARefusedRequestTakenAfterALateDeliveryExcusesNothing(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	id := f.recoverEvent(live)
	f.clock.advance(lateBy)
	f.alive(pre)
	f.live(1, pre, lateBy)
	f.advance(time.Second)
	f.refuseEvent(id)
	f.snapshotComplete(1, live, id) // the API did publish it
	f.sessionAlive(1, live)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet && l.genuine, true, "a genuine start")
	before := len(f.snapshots(pre))
	f.live(1, pre, time.Second)
	f.advance(10 * time.Millisecond)
	expectCalls(t, f, pre, before+1, "one recovery once on time")
}

// A replay still delivered after its request ended is replay traffic all the same, to its
// last message: what waited behind it is excused.
func TestReplay_ReplayDeliveredAfterItsRequestEndedExcusesWhatWaitedBehindIt(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	id := f.recoverEvent(live)
	f.advance(time.Second)
	f.refuseEvent(id)
	f.processed(1, live, f.now(), id) // a message of it after the end
	first := f.now()
	f.clock.advance(10 * time.Second)
	f.processed(1, live, f.now(), id) // and another, ten seconds later
	f.clock.advance(12 * time.Second)
	f.alive(pre)                 // the clock offset is fresh
	at := first.Add(time.Second) // generated between the two, so queued behind the second
	f.m.processed(sid(1), f.gen(1), pre, at, at, f.stamp(), 0)
	expect(t, laneOf(f, 1, pre).genuine, false, "queued behind the replay")
}

// A late delivery taken while a request is awaited is a start at once; the delay recovery
// that follows covers it, and nothing more is asked once the request ends.
func TestReplay_LateDeliveryWhileARequestIsAwaitedIsAskedForOnce(t *testing.T) {
	f, _ := lateLane(t)
	lateFor(f, 30*time.Second)
	id := f.recoverEvent(live) // awaited, nothing of it taken
	f.live(1, pre, lateBy)
	f.advance(time.Second)
	f.live(1, pre, time.Second) // on time
	f.advance(10 * time.Millisecond)
	first := f.lastSnapshot(pre)
	f.complete(first, 1)
	f.refuseEvent(id)
	f.runWithAlives(3 * time.Minute)
	f.live(1, pre, time.Second)
	f.runWithAlives(3 * time.Minute)
	expect(t, len(f.snapshots(pre)), 2, "the first recoveries and the delay recovery, nothing more")
}
