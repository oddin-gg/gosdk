package recovery

import (
	"fmt"
	"testing"
	"time"
)

// The session's replay record judges a delivery by the episodes in effect when the session
// took it: a request that delivered no replay excludes nothing, a later episode does not
// hide a delivery taken before it, and an episode ends at the latest end of its requests.

// A request that ends without a replay was no replay: what was late and taken while it was
// awaited is late evidence once it ends, and nothing before. A request of which a message
// was taken was a replay, and what was taken in it says nothing.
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
				f.runWithAlives(2 * time.Second)
				if seen {
					f.processed(1, live, f.now(), id) // a message of its snapshot
				}
				f.live(1, pre, lateBy) // another producer's, late
				l := laneOf(f, 1, pre)
				expect(t, l.lateSet, false, "nothing is decided while the request is awaited")
				end(f, id)
				if name == "lost" {
					// the lane's evidence went with the queue it was taken from
					return
				}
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

// The end of overlapping replays is the latest end stamp of its requests: a marker taken
// earlier than another request's end, handled after it, does not move the end back.
func TestReplay_OlderMarkerDoesNotMoveTheEndBack(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	first := f.recoverEvent(live)
	second := f.recoverEvent(pre)
	f.processed(1, pre, f.now(), second) // a message of the second replay
	marker := f.stamp()                  // its marker, taken now, handled later
	f.advance(2 * time.Second)
	generated := f.now() // queued behind the first replay's end
	f.advance(time.Second)
	f.refuseEvent(first) // the first ends later than the marker was taken
	f.runWithAlives(27 * time.Second)
	taken := f.stamp()
	f.m.snapshotComplete(sid(1), pre, second, marker)
	f.m.processed(sid(1), f.gen(1), pre, generated, generated, taken, 0)
	expect(t, laneOf(f, 1, pre).lateSet, false, "generated before the episode ended: behind it")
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
