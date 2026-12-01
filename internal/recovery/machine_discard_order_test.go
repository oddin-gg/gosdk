package recovery

import (
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// What a recovery dropped for a disabled producer leaves does not depend on the order in which
// the machine learns the facts around it: the drop, the producer enabled again, the end of the
// recovery, a lost channel, a tick, or a start the client sets.

// The producer is up while the net asks for its recovery; its snapshot is dropped while it is
// disabled, and it is enabled again before anything asks the replacement. The replacement does
// not go out while the producer still says it is up, whichever of the acceptance and an alive
// asks it.
func TestDiscardOrder_ReplacementGoesOutOnlyWithTheProducerDown(t *testing.T) {
	for _, acceptedFirst := range []bool{true, false} {
		name := "dropped before the acceptance"
		if acceptedFirst {
			name = "dropped after the acceptance"
		}
		t.Run(name, func(t *testing.T) {
			f := netWithResetPending(t)
			r := f.lastSnapshot(live)
			expectDown(t, f.feed, live, false, "the live producer during the preflight")
			f.cat.disabled[live] = true
			if acceptedFirst {
				f.accept(r)
			}
			f.m.recoveryDiscarded(sid(1), live, r.requestID)
			delete(f.cat.disabled, live)
			var upAtRequest []bool
			f.out.onRequest = func(c snapshotRequest) {
				if c.producerID == live {
					upAtRequest = append(upAtRequest, !f.isDown(live))
				}
			}
			if acceptedFirst {
				f.alive(live)
			} else {
				f.accept(r)
			}
			if len(upAtRequest) == 0 {
				t.Fatal("no replacement was asked for")
			}
			expect(t, upAtRequest[0], false, "the live producer up as its replacement went out")
			f.complete(f.lastSnapshot(live), 1)
			expectDown(t, f.feed, live, false, "the live producer once the replacement completed")
			down := false
			for _, c := range f.statusesOf(live) {
				down = down || (c.down && c.cause == causeRecoveryDiscarded)
			}
			expect(t, down, true, "the live producer told down for the dropped recovery")
		})
	}
}

// A producer that has not recovered yet falls silent: its recovery covers that outage and the
// lanes' seed gaps. The only session drops it, so the outage is the session's own gap now. A
// start the client sets later than the outage began replaces the seed, as it does with no drop,
// but not the outage: what the producer did not send is missing whatever the start, as a gap of
// the producer's own, which a start never moves, would have kept it.
func TestDiscardOrder_StartSetAfterTheDropKeepsTheOutageOfAProducerNotRecoveredYet(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		name := "received"
		if dropped {
			name = "dropped"
		}
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			f.cat.from[live] = f.now().Add(-2 * time.Hour)
			f.open(1, all)
			f.startFeed()
			f.alive(live)
			f.advance(25 * time.Second) // silent before its first recovery completed
			tr := f.m.byID[live]
			if tr.gap == nil {
				t.Fatal("the silent producer has no gap of its own")
			}
			outage := tr.gap.from
			f.alive(live)
			r := f.lastSnapshot(live)
			if dropped {
				f.cat.disabled[live] = true
				f.m.recoveryDiscarded(sid(1), live, r.requestID)
				f.accept(r)
			} else {
				// refused: the outage stays the producer's own gap, and the producer has not
				// recovered
				f.refuse(r)
			}
			expect(t, tr.everRecovered, false, "the live producer recovered")
			f.m.rewind(live, outage.Add(10*time.Second))
			delete(f.cat.disabled, live)
			if got := f.m.oldestGap(tr); got.After(outage) {
				t.Fatalf("the next recovery starts at %s, after the outage began at %s", fmtTime(got), fmtTime(outage))
			}
		})
	}
}

// A recovery a session dropped may still have messages on their way to it, queued ahead of the
// replacement's snapshot_complete: they put off the replacement's deadline whatever ended the
// dropped recovery, the drop itself, the API's acceptance with nobody left awaited, or the
// marker of another session.
func TestDiscardOrder_LateMessagesOfADroppedRecoveryPutOffTheReplacementWhateverEndedIt(t *testing.T) {
	for _, ending := range []string{"the drop", "the acceptance", "another session's marker"} {
		t.Run(ending, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.bothUp(1, 2)
			f.advance(5 * time.Second)
			f.m.channelLost(sid(1))
			f.m.channelReopened(sid(1))
			f.alive(live)
			r := f.lastSnapshot(live)
			if ending == "the drop" {
				f.snapshotComplete(2, live, r.requestID)
				f.accept(r)
			}
			f.cat.disabled[live] = true
			f.m.recoveryDiscarded(sid(1), live, r.requestID)
			switch ending {
			case "the acceptance":
				f.close(2)
				f.accept(r)
			case "another session's marker":
				f.accept(r)
				f.snapshotComplete(2, live, r.requestID)
			}
			expect(t, f.inFlight(live), 0, "the dropped recovery in flight")
			delete(f.cat.disabled, live)
			if s := f.untilReasked(r, time.Minute); s < 0 {
				t.Fatal("the recovery was not asked again")
			}
			second := f.lastSnapshot(live)
			f.accept(second)
			f.runWithAlives(f.m.settings.snapshotCompleteTimeout - 30*time.Second)
			// what the dropped recovery sent arrives late, ahead of the replacement's own
			f.processed(1, live, f.now(), r.requestID)
			f.runWithAlives(time.Minute)
			expect(t, f.inFlight(live), second.requestID, "the replacement in flight after the dropped recovery's message")
		})
	}
}

// The same for an event recovery a session dropped and another completed: what it sent to the
// session that dropped it is still ahead of a recovery asked for after it.
func TestDiscardOrder_LateMessagesOfADroppedEventRecoveryThatCompletedPutOffALaterRecovery(t *testing.T) {
	f, id := twoSessionsWithAnEventRecovery(t, true)
	f.m.recoveryDiscarded(sid(1), live, id)
	delete(f.cat.disabled, live)
	f.snapshotComplete(2, live, id)
	f.expectEnded(id, types.RecoveryStatusCompleted)
	f.m.channelLost(sid(2))
	f.m.channelReopened(sid(2))
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.runWithAlives(f.m.settings.snapshotCompleteTimeout - 30*time.Second)
	f.processed(1, live, f.now(), id)
	f.runWithAlives(time.Minute)
	expect(t, f.inFlight(live), r.requestID, "the recovery in flight after the event recovery's late message")
}
