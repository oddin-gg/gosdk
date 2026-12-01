package recovery

import (
	"fmt"
	"testing"
	"time"
)

// The session's replay record judges a delivery by the requests in effect when the session
// took it: a request that delivered no replay excludes nothing, a later one does not hide
// a delivery taken before it, and overlapping replays end at the latest end of them.

// A request that ends without a replay was no replay: what was late and taken while it was
// awaited is late evidence once it ends and the session has taken something since, and
// nothing before. A request of which a message was taken was a replay, and what was taken
// in it says nothing.
func TestReplay_RequestThatEndedWithoutAReplayExcludedNothing(t *testing.T) {
	endings := map[string]func(f *feed, id int){
		"refused":   func(f *feed, id int) { f.advance(30 * time.Second); f.refuseEvent(id) },
		"timed out": func(f *feed, _ int) { f.advance(6*time.Hour + time.Second) },
		"lost":      func(f *feed, _ int) { f.connectionDown(); f.m.connectionUp() },
	}
	for name, end := range endings {
		for _, seen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, seen %v", name, seen), func(t *testing.T) {
				f := upWith(t, all)
				f.runWithAlives(30 * time.Second)
				f.live(1, pre, 0)
				checkpoint := laneOf(f, 1, pre).checkpoint
				id := f.recoverEvent(live)
				quietFor(f, 29*time.Second) // nothing for the session: the late delivery is after its checkpoint
				if seen {
					f.processed(1, live, f.now(), id) // a message of its snapshot
				}
				f.live(1, pre, lateBy) // another producer's, late
				l := laneOf(f, 1, pre)
				expect(t, l.lateSet, false, "nothing is decided while the request is awaited")
				expect(t, l.checkpoint.After(checkpoint), true, "the late delivery moved the checkpoint")
				end(f, id)
				if name == "lost" {
					// the lane's evidence went with the queue it was taken from, and the
					// recovery that replaces it starts where the lane may have lost messages
					// from: the checkpoint before the late delivery, unless it was behind a replay
					f.runWithAlives(12 * time.Second)
					if !seen {
						expectTime(t, f.lastSnapshot(pre).after, checkpoint, "the replacement recovery starts before the late delivery")
					}
					return
				}
				expect(t, l.lateSet, false, "nothing is decided before the session takes something after the end")
				f.sessionAlive(1, live)
				expect(t, l.lateSet, !seen, "the late start, unless the request had a replay")
				if !seen {
					expectTime(t, l.lateFrom, checkpoint, "its start")
				}
			})
		}
	}
}

// A late delivery taken before two requests, handled after both were issued and the first
// ended, was ahead of both: it records the late start.
func TestReplay_DeliveryTakenBeforeBothRequestsIsEvidence(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	checkpoint := laneOf(f, 1, pre).checkpoint
	taken := f.stamp()
	generated := f.now().Add(-lateBy) // generated before the first request ends
	f.advance(time.Second)
	first := f.recoverEvent(live)
	f.acceptEvent(first)
	f.advance(time.Second)
	f.snapshotComplete(1, live, first) // the first replay ends for the session
	f.advance(time.Second)
	f.recoverEvent(pre) // the second request
	f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0)
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "taken before either request: a late start")
	expectTime(t, l.lateFrom, checkpoint, "its start")
}

// Overlapping replays end at the latest end stamp of them: a marker taken earlier than
// another replay's end, handled after it, does not move the end back.
func TestReplay_OlderMarkerDoesNotMoveTheEndBack(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	first := f.recoverEvent(live)
	second := f.recoverEvent(pre)
	f.processed(1, live, f.now(), first) // a message of the first replay
	f.processed(1, pre, f.now(), second) // and of the second
	marker := f.stamp()                  // its marker, taken now, handled later
	f.advance(2 * time.Second)
	generated := f.now() // queued behind the first replay's end
	f.advance(time.Second)
	f.refuseEvent(first) // the first ends later than the marker was taken
	f.runWithAlives(27 * time.Second)
	taken := f.stamp()
	f.m.snapshotComplete(sid(1), pre, second, marker)
	f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0)
	expect(t, laneOf(f, 1, pre).lateSet, false, "generated before the replays ended: behind them")
}

// A snapshot message taken during a quiet spell does not revive an on-time sample from
// before it: the lane that was found late there is released only by a sample taken after.
func TestReplay_SnapshotMessageDoesNotReviveOnTimeEvidenceFromBeforeAQuietSpell(t *testing.T) {
	f, _ := lateLane(t)
	tr := f.m.byID[pre]
	tr.delayNotBefore = f.m.mono() + time.Hour // the wait for the next delay recovery
	f.advance(time.Second)
	f.live(1, pre, time.Second) // an on-time sample: the start is kept for the wait
	f.advance(10 * time.Millisecond)
	expect(t, laneOf(f, 1, pre).lateSet, true, "kept for the wait")
	id := f.recoverEvent(pre)
	quietFor(f, 25*time.Second) // the lane takes nothing: found late, with a replay open
	f.processed(1, pre, f.now(), id)
	tr.delayNotBefore = f.m.mono() // the wait is over
	f.advance(time.Second)
	l := laneOf(f, 1, pre)
	expect(t, l.gap == nil, true, "no delay gap from a sample taken before the quiet spell")
	expect(t, l.lateSet, true, "the late start is kept")
}

// Every way an event recovery ends leaves the session's replay closed, so that a late
// message generated after the end records the late start.
func TestReplay_EveryEndingOfAnEventRecoveryClosesTheSessionsReplay(t *testing.T) {
	endings := map[string]func(f *feed, id int){
		"completed": func(f *feed, id int) { f.acceptEvent(id); f.snapshotComplete(1, live, id) },
		"refused":   func(f *feed, id int) { f.refuseEvent(id) },
		"lost connection": func(f *feed, _ int) {
			f.connectionDown()
			f.m.connectionUp()
		},
		"expired":      func(f *feed, _ int) { f.advance(6*time.Hour + time.Second) },
		"lost channel": func(f *feed, _ int) { f.lost(1); f.reopened(1) },
	}
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			f := upWith(t, all)
			f.runWithAlives(30 * time.Second)
			id := f.recoverEvent(live)
			f.processed(1, live, f.now(), id) // part of its replay was taken
			end(f, id)
			drain(f)
			expect(t, f.m.session(sid(1)).replay.busy(), false, "no replay is open")
			f.runWithAlives(30 * time.Second)
			drain(f)
			f.runWithAlives(30 * time.Second)
			expect(t, f.m.session(sid(1)).replay.busy(), false, "still none")
			f.live(1, pre, lateBy) // generated after the end
			expect(t, laneOf(f, 1, pre).lateSet, true, "a late start")
		})
	}
}

// drain completes every recovery of a producer in flight, as many times as it takes:
// what a lost queue or a producer that went down asks for goes out on its own.
func drain(f *feed) {
	f.t.Helper()
	for range 5 {
		for _, p := range []int{pre, live} {
			if f.inFlight(p) != 0 {
				f.complete(f.lastSnapshot(p), 1)
			}
		}
	}
}

// provisionalLane is a feed whose session took a late delivery of the prematch producer
// while an event recovery of the live producer was awaited with nothing of it seen: the
// checkpoint moved on, and the start before it is kept provisionally. It returns the
// checkpoint from before the delivery and the event recovery's id.
func provisionalLane(t *testing.T) (f *feed, before time.Time, id int) {
	t.Helper()
	f = upWith(t, all)
	f.runWithAlives(30 * time.Second)
	id = f.recoverEvent(live)
	quietFor(f, 29*time.Second) // the session takes nothing; the producers' alives go on
	before = laneOf(f, 1, pre).checkpoint
	f.live(1, pre, lateBy)
	l := laneOf(f, 1, pre)
	expect(t, len(l.maybe), 1, "kept provisionally")
	expect(t, l.checkpoint.After(before), true, "the checkpoint moved on")
	expectTime(t, l.start(), before, "the start goes back to it")
	return f, before, id
}

// A queue lost, a connection lost or a reset with the replay undecided: the recovery that
// replaces what the queue held starts before the late delivery.
func TestReplay_QueueLostWithAnUndecidedReplayRecoversFromBeforeTheLateDelivery(t *testing.T) {
	losses := map[string]func(f *feed){
		"channel lost": func(f *feed) { f.lost(1); f.reopened(1); f.alive(pre) },
		"connection lost": func(f *feed) {
			f.connectionDown()
			f.m.connectionUp()
			f.alive(pre)
		},
		"reset": func(f *feed) {
			f.m.session(sid(1)).underway = 1
			f.resetDoneOf(sid(1), 1, true)
			f.alive(pre)
		},
	}
	for name, lose := range losses {
		t.Run(name, func(t *testing.T) {
			f, before, _ := provisionalLane(t)
			lose(f)
			f.advance(time.Second)
			expectTime(t, f.lastSnapshot(pre).after, before, "the recovery starts before the late delivery")
		})
	}
}

// Closing with the replay undecided: the resume point the client saves is before the late
// delivery, and the close that ends the event recovery does not move it.
func TestReplay_ResumePointAtCloseIsBeforeTheUndecidedLateDelivery(t *testing.T) {
	f, before, _ := provisionalLane(t)
	point, _ := f.resume(pre)
	expectTime(t, point, before, "the point already accounts for it")
	f.m.beginClosing()
	f.m.close()
	point, _ = f.resume(pre)
	expectTime(t, point, before, "and the close keeps it")
}

// A message of another producer carrying the id of a request is no sign of its replay.
func TestReplay_MessageOfAnotherProducerWithTheRequestIdIsNoReplay(t *testing.T) {
	for _, kind := range []string{"event recovery", "recovery"} {
		t.Run(kind, func(t *testing.T) {
			f := upWith(t, all)
			f.runWithAlives(30 * time.Second)
			var id int
			if kind == "event recovery" {
				id = f.recoverEvent(live)
			} else {
				f.unsubscribed(live)
				id = f.lastSnapshot(live).requestID
			}
			s := f.m.session(sid(1))
			f.processed(1, pre, f.now(), id)
			expect(t, s.replay.pending[id].seen, false, "the other producer's message says nothing")
			f.live(1, pre, lateBy)
			expect(t, len(laneOf(f, 1, pre).maybe), 1, "still provisional")
			f.processed(1, live, f.now(), id)
			expect(t, s.replay.pending[id].seen, true, "the request's own producer's does")
			expect(t, len(laneOf(f, 1, pre).maybe), 0, "and drops what was kept")
		})
	}
}

// A retained late start takes an up producer down for the processing delay, also when the
// clock offset lapses before the next look and the lane is neither late nor held.
func TestReplay_RetainedLateStartTakesAnUpProducerDown(t *testing.T) {
	settings := defaultSettings()
	settings.maxInactivity = 35 * time.Second
	f := newFeedWith(t, settings, statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.bothUp(1)
	f.runWithAlives(30 * time.Second)
	expectDown(t, f, pre, false, "up")
	f.clock.advance(19 * time.Second) // no tick; the offset is fresh for 20 s after an alive
	f.live(1, pre, 40*time.Second)
	expect(t, laneOf(f, 1, pre).lateSet, true, "a late start")
	f.advance(2 * time.Second) // the offset has lapsed: neither late nor held by the measurement
	expect(t, f.m.byID[pre].delayed, false, "not late by the current measurement")
	expectDown(t, f, pre, true, "down for the processing delay: the start is not recovered")
}

// A request that delivers nothing does not stretch a replay that overlapped it: what the
// session takes late after the real replay ended, generated after that end, is late
// evidence once the request that delivered nothing has ended too.
func TestReplay_RequestWithoutAReplayDoesNotStretchAnOverlappingReplay(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.live(1, pre, 0)
	unseen := f.recoverEvent(live) // nothing of it is ever taken
	replayed := f.recoverEvent(pre)
	f.acceptEvent(replayed)
	f.processed(1, pre, f.now(), replayed) // a message of its replay
	f.advance(time.Second)
	f.snapshotComplete(1, pre, replayed) // the real replay ended
	quietFor(f, 29*time.Second)          // the session takes nothing; the producers' alives go on
	checkpoint := laneOf(f, 1, pre).checkpoint
	f.live(1, pre, lateBy) // generated after the real replay ended, taken late
	f.advance(time.Second)
	f.refuseEvent(unseen)
	f.sessionAlive(1, live) // the session takes something after the end
	l := laneOf(f, 1, pre)
	expect(t, l.lateSet, true, "a late start")
	expectTime(t, l.lateFrom, checkpoint, "before the late delivery")
}

// The silence of a lane while the session takes another producer's replay is the replay's:
// a look at the clock after the marker and before the lane's next delivery sets no start,
// and the lane asks for nothing once it is on time.
func TestReplay_SilenceDuringAReplayStartsNothingAfterItsMarker(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.alive(live)
	for range 40 { // the session takes the live producer's replay, nothing of the prematch one
		f.clock.advance(time.Second)
		if int(f.now().Sub(f.start)/time.Second)%10 == 0 {
			f.alive(pre)
			f.alive(live)
		}
		f.processed(1, live, f.now().Add(-time.Hour), r.requestID)
		f.m.tick()
	}
	expect(t, laneOf(f, 1, pre).lateSet, false, "nothing during the replay")
	f.snapshotComplete(1, live, r.requestID)
	f.advance(time.Second) // a look at the clock before the prematch lane takes anything
	expect(t, laneOf(f, 1, pre).lateSet, false, "the silence was the replay's")
	f.live(1, pre, 42*time.Second) // queued behind the replay
	f.advance(time.Second)
	before := len(f.snapshots(pre))
	f.live(1, pre, time.Second) // on time
	f.advance(time.Second)
	expectCalls(t, f, pre, before, "no delay recovery")
}

// A request that ended with nothing of it handled is not decided until the session has
// taken something after the end that says every delivery taken before it was handled: a
// snapshot message taken before the end and reported after it still proves the replay. An
// alive held behind a message that has not settled says nothing of that message.
func TestReplay_RequestThatEndedIsDecidedOnceTheSessionSettledPastTheEnd(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot message %v", snapshot), func(t *testing.T) {
			f, before, id := provisionalLane(t)
			taken := f.stamp() // a message of the request, reported later
			f.advance(time.Second)
			f.refuseEvent(id)
			f.m.sessionAlive(sid(1), f.gen(1), live, f.now(), f.now(), f.stamp(), true, true) // held
			l := laneOf(f, 1, pre)
			expect(t, l.lateSet, false, "not decided while a delivery taken before the end may be unreported")
			if snapshot {
				f.m.processed(sid(1), f.gen(1), live, taken.Wall(), taken.Wall(), taken, id)
			}
			f.sessionAlive(1, live)
			expect(t, l.lateSet, !snapshot, "a late start unless the request had a replay")
			expect(t, len(l.maybe), 0, "nothing kept provisionally")
			if !snapshot {
				expectTime(t, l.lateFrom, before, "its start")
			}
		})
	}
}

// What a lane keeps provisionally waits on the requests pending when it was taken: a request
// issued after a delivery and seen to be a replay does not drop it, and it becomes the late
// start once the request it waits on ends with nothing of it taken.
func TestReplay_ReplayOfALaterRequestDoesNotDropWhatWasTakenBeforeIt(t *testing.T) {
	f, before, first := provisionalLane(t)
	f.advance(time.Second)
	second := f.recoverEvent(pre)
	f.advance(time.Second)
	f.live(1, pre, lateBy) // waits on both requests
	l := laneOf(f, 1, pre)
	expect(t, len(l.maybe), 2, "two provisional starts")
	f.processed(1, pre, f.now(), second) // the second request is a replay
	expect(t, len(l.maybe), 1, "what waited on it is dropped, the earlier one is kept")
	f.advance(time.Second)
	f.refuseEvent(first)
	f.sessionAlive(1, live)
	expect(t, l.lateSet, true, "the earlier delivery is late evidence")
	expectTime(t, l.lateFrom, before, "its start")
}
