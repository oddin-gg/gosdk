package recovery

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/types"
)

// The close of the actor settles the resume point: every fact queued is handled as the running
// machine handles it, within a deadline that moves on with each one, then the held late alives
// are judged and the point is decided over the settled state (finish, machine.settleAtClose).
// What the deadline leaves unhandled takes the fallback (machine.unhandledAtClose).

// missedFullActor is a rig with session 2 opened during the producer's second full snapshot,
// which completed for session 1 only: session 2's lane missed a full snapshot and is quiet, and
// has taken a message. The producer's point is a time.
func missedFullActor(t *testing.T) *actorRig {
	t.Helper()
	r := newActorRig(t)
	blockRecoveryPosts(r)
	r.startWith(types.AllMessageInterest, 1)
	r.postAlive(liveID, true)
	r.a.drain()
	first := r.a.machine.byID[liveID].active.requestID
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
	// session 1's queue is lost while it keeps the completion's jump: a second full snapshot
	r.clock.advance(time.Second)
	r.a.handle(factChannelLost{session: sid(1), gen: 1})
	r.a.handle(factChannelReopened{session: sid(1), gen: 2})
	r.postAlive(liveID, true)
	r.a.drain()
	second := r.a.machine.byID[liveID].active
	if second == nil || !second.after.IsZero() {
		t.Fatalf("setup: no second full snapshot in flight (%+v)", second)
	}
	// session 2 opens during it, and it completes for session 1 alone
	r.a.handle(factOpened{session: sid(2), interest: types.AllMessageInterest, at: r.stamp()})
	r.a.handle(factChannelReopened{session: sid(2), gen: 1})
	r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: second.requestID, taken: r.stamp()})
	r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: second.requestID})
	r.clock.advance(time.Second)
	taken := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: taken.Wall(), taken: taken})
	r.postAlive(liveID, true)
	r.drainAll()
	m := r.a.machine
	two := m.session(sid(2)).lane(liveID)
	if !two.missedFull || two.gap != nil || two.late || two.lateSet || len(two.held) > 0 || m.byID[liveID].active != nil || m.owesFullSnapshot(m.byID[liveID]) {
		t.Fatalf("setup: lane %+v is not a quiet lane that missed a full snapshot", two)
	}
	if r.timestampForRecovery(liveID).IsZero() {
		t.Fatal("setup: the point is the zero time already")
	}
	return r
}

// closeWith queues the facts, closes with that progress window and returns the point and how
// many closes left facts unhandled.
func closeWith(r *actorRig, finishWait time.Duration, facts ...fact) (time.Time, uint64) {
	r.a.finishWait = finishWait
	for _, f := range facts {
		r.a.postEssential(f)
	}
	r.closeBeforeRunning()
	return r.timestampForRecovery(liveID), r.a.counters.unhandledAtClose.Load()
}

// A fact queued when the close comes, of the kinds that open a gap or a late start for a lane
// that missed a full snapshot, is handled by the close (the point is the zero time as the running
// machine would ask it) and, when the deadline leaves it, the fallback gives the zero time too.
func TestActorClose_QueuedFactsOfAMissedFullLaneAreHandledOrTheFallbackIsTheZero(t *testing.T) {
	cases := []struct {
		name  string
		setUp func(r *actorRig)
		facts func(r *actorRig) []fact
	}{
		{"loss of the queue", func(r *actorRig) {}, func(r *actorRig) []fact {
			return []fact{factChannelLost{session: sid(2), gen: 1}}
		}},
		{"a fresh alive that makes the lane late", func(r *actorRig) { r.clock.advance(30 * time.Second) },
			func(r *actorRig) []fact {
				r.postAlive(liveID, true)
				return nil
			}},
	}
	for _, c := range cases {
		for _, left := range []bool{false, true} {
			name := c.name + ", handled"
			wait, want := 2*time.Second, uint64(0)
			if left {
				name = c.name + ", left to the fallback"
				wait, want = 0, 1
			}
			t.Run(name, func(t *testing.T) {
				r := missedFullActor(t)
				c.setUp(r)
				point, unhandled := closeWith(r, wait, c.facts(r)...)
				if unhandled != want {
					t.Fatalf("unhandled-at-close = %d, want %d", unhandled, want)
				}
				if !point.IsZero() {
					t.Fatalf("the point = %v, want the zero time (a full snapshot)", point)
				}
			})
		}
	}
}

// A SetProducerEnabled just before the close, with no tick since: the close reads the enable
// epoch first, so the lane that missed a full snapshot is held for the disabled period.
func TestActorClose_ProducerDisabledJustBeforeTheCloseIsReadFirst(t *testing.T) {
	r := missedFullActor(t)
	if err := r.pm.SetProducerState(t.Context(), liveID, false); err != nil {
		t.Fatal(err)
	}
	if two := r.a.machine.session(sid(2)).lane(liveID); two.disabledSet {
		t.Fatal("setup: the machine has read the disable already")
	}
	point, unhandled := closeWith(r, 2*time.Second)
	if unhandled != 0 || !point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and the zero time", unhandled, point)
	}
}

// The close drains with a deadline that moves on with each fact handled: a queue that keeps being
// handled is drained whole although it takes longer than the window, one that stops is left.
func TestActorClose_DrainDeadlineMovesOnWithProgressAndIsCappedByTheClose(t *testing.T) {
	const window = 10 * time.Second
	run := func(t *testing.T, step time.Duration, n int, by time.Duration) (handled int, left uint64) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1)
		r.postAlive(liveID, true)
		r.a.drain()
		var fake atomic.Int64
		start := time.Now()
		r.a.now = func() time.Time { return start.Add(time.Duration(fake.Load())) }
		r.a.finishWait = window
		// the close's own deadline, which the bounded stop would set from its context
		deadline := start.Add(by)
		r.a.closeBy.Store(&deadline)
		var count atomic.Int64
		r.a.setBeforeHandle(func(fact) {
			count.Add(1)
			fake.Add(int64(step))
		})
		for range n {
			r.a.postEssential(factRewind{producer: liveID, to: time.Time{}})
		}
		r.closeBeforeRunning()
		return int(count.Load()), r.a.counters.unhandledAtClose.Load()
	}
	t.Run("progress refreshes it", func(t *testing.T) {
		// 20 facts of 6 s each: 120 s in all, far beyond the 10 s window, each inside it
		if handled, left := run(t, 6*time.Second, 20, time.Hour); handled != 20 || left != 0 {
			t.Fatalf("handled %d, left-over closes %d, want all 20 drained", handled, left)
		}
	})
	t.Run("the close's deadline caps it", func(t *testing.T) {
		if handled, left := run(t, 6*time.Second, 20, 15*time.Second); handled != 3 || left != 1 {
			t.Fatalf("handled %d, left-over closes %d, want 3 handled (6, 12, 18 s) and the rest left", handled, left)
		}
	})
}

// The close ends in bounded time with nothing left of the actor: its loop has exited and the
// requests' goroutines are joined (stopBounded reports it), with facts queued and a deadline spent.
func TestActorClose_EndsWithTheActorGoneWhateverIsLeft(t *testing.T) {
	r := missedFullActor(t)
	r.a.finishWait = 0
	for range 50 {
		r.a.postEssential(factRewind{producer: liveID, to: time.Time{}})
	}
	r.closeBeforeRunning()
	select {
	case <-r.a.done:
	default:
		t.Fatal("the actor's loop is still running after the close")
	}
	if left := r.a.counters.unhandledAtClose.Load(); left != 1 {
		t.Fatalf("unhandled-at-close = %d, want 1", left)
	}
}

// A disable and an enable of the producer with no tick between, then the close with the
// closure of the session that missed the full snapshot queued: the close reads the changed epoch
// before it handles the closure, so the lane has the enabled-again gap, which asks the full
// snapshot, when the session disappears. Read after the facts, the epoch would find no lane.
func TestActorClose_DisableAndEnableBeforeTheCloseAreReadBeforeAQueuedClosure(t *testing.T) {
	r := missedFullActor(t)
	for _, enabled := range []bool{false, true} {
		if err := r.pm.SetProducerState(t.Context(), liveID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	if two := r.a.machine.session(sid(2)).lane(liveID); two.disabledSet || two.gap != nil {
		t.Fatal("setup: the machine has read the toggle already")
	}
	point, unhandled := closeWith(r, 2*time.Second, factClosed{session: sid(2)})
	if unhandled != 0 || !point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and the zero time", unhandled, point)
	}
}

// A producer whose only handled alive was unsubscribed, after its recovery completed
// and live messages moved the point on: an unsubscribed alive left unhandled at the
// close takes the point back to the first alive, as handling it does; a subscribed
// alive left unhandled, or another essential fact that opens no gap, does not.
func TestActorClose_UnsubscribedAliveLeftUnhandledTakesThePointBackToTheFirstAlive(t *testing.T) {
	base := time.Now().Truncate(time.Millisecond)
	run := func(t *testing.T, finishWait time.Duration, queued func(r *actorRig)) (point, first, moved time.Time) {
		t.Helper()
		r := newActorRigAs(t, func(pm *producer.Manager, clock *fakeClock) {
			clock.wall = base
			seed := clock.Now().Wall().Add(-10 * time.Minute)
			if err := pm.SetProducerRecoveryFromTimestamp(t.Context(), liveID, seed); err != nil {
				t.Fatal(err)
			}
		})
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1)
		first = r.stamp().Wall()
		r.postAlive(liveID, false)
		r.a.drain()
		firstReq := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: firstReq, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: firstReq})
		r.clock.advance(10 * time.Second)
		taken := r.stamp()
		r.a.postSample(factProcessed{gen: 1, session: sid(1), producer: liveID, generatedAt: taken.Wall(), taken: taken})
		r.drainAll()
		moved = taken.Wall()
		if got := r.timestampForRecovery(liveID); !got.Equal(moved) {
			t.Fatalf("setup: the point = %v, want %v after the live message", got, moved)
		}
		queued(r)
		r.a.finishWait = finishWait
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), first, moved
	}
	t.Run("an unsubscribed alive left unhandled", func(t *testing.T) {
		queued := func(r *actorRig) {
			r.clock.advance(5 * time.Second)
			r.postAlive(liveID, false)
		}
		handled, handledFirst, _ := run(t, 2*time.Second, queued)
		unhandled, unhandledFirst, _ := run(t, 0, queued)
		if !handled.Equal(handledFirst) {
			t.Fatalf("handled, the point = %v, want the first alive %v", handled, handledFirst)
		}
		if !unhandled.Equal(unhandledFirst) {
			t.Fatalf("left unhandled, the point = %v, want the first alive %v", unhandled, unhandledFirst)
		}
		if unhandled.After(handled) {
			t.Fatalf("left unhandled, the point = %v, later than %v when handled", unhandled, handled)
		}
	})
	t.Run("a subscribed alive left unhandled", func(t *testing.T) {
		queued := func(r *actorRig) {
			r.clock.advance(5 * time.Second)
			r.postAlive(liveID, true)
		}
		for _, finishWait := range []time.Duration{2 * time.Second, 0} {
			point, first, moved := run(t, finishWait, queued)
			if point.Equal(first) || !point.Equal(moved) {
				t.Fatalf("finish %v: the point = %v, want %v (the point before the close), not the first alive %v", finishWait, point, moved, first)
			}
		}
	})
	t.Run("another essential fact that opens no gap", func(t *testing.T) {
		queued := func(r *actorRig) {
			r.a.postEssential(factRewind{producer: liveID, to: time.Time{}, at: r.stamp()})
		}
		for _, finishWait := range []time.Duration{2 * time.Second, 0} {
			point, first, moved := run(t, finishWait, queued)
			if point.Equal(first) || !point.Equal(moved) {
				t.Fatalf("finish %v: the point = %v, want %v (the point before the close), not the first alive %v", finishWait, point, moved, first)
			}
		}
	})
}
