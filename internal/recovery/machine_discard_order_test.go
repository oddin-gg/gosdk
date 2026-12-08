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
// asks it: the producer is down for being enabled again, the cause of the gap the drop's
// joined.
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
				down = down || (c.down && c.cause == causeEnabledAgain)
			}
			expect(t, down, true, "the live producer told down for being enabled again")
		})
	}
}

// The same producer's alive comes first after it is enabled, while the dropped recovery, which
// awaits nobody, waits for the API's answer, so nothing can be asked yet: the alive, which sees
// the enable, puts the producer down, not the next tick.
func TestDiscardOrder_AliveAfterTheEnablingPutsTheProducerDown(t *testing.T) {
	f := netWithResetPending(t)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	delete(f.cat.disabled, live)
	expectDown(t, f.feed, live, false, "the live producer before its alive")
	f.alive(live)
	expect(t, f.inFlight(live), r.requestID, "the recovery in flight, unanswered")
	expectDown(t, f.feed, live, true, "the live producer at its alive")
	expect(t, f.lastStatus(live).cause, causeEnabledAgain, "the cause")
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
			f.m.rewind(live, outage.Add(10*time.Second), f.stamp())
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
			f.lost(1)
			f.reopened(1)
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
	f.lost(2)
	f.reopened(2)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.runWithAlives(f.m.settings.snapshotCompleteTimeout - 30*time.Second)
	f.processed(1, live, f.now(), id)
	f.runWithAlives(time.Minute)
	expect(t, f.inFlight(live), r.requestID, "the recovery in flight after the event recovery's late message")
}

// olderGapClosedNewerSessionAwaited is session 1 with a gap older than session 2's checkpoint,
// the live recovery asked from it, and session 1 closed: the recovery awaits session 2 only,
// which had no gap of its own.
func olderGapClosedNewerSessionAwaited(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.runWithAlives(30 * time.Second)
	f.reopened(1)
	r := f.lastSnapshot(live)
	if f.inFlight(live) != r.requestID {
		t.Fatal("no live recovery in flight")
	}
	f.close(1)
	cp2, _ := f.checkpoint(2, live)
	if !r.after.Before(cp2) || f.laneGap(2, live) {
		t.Fatal("session 2 has a gap, or a checkpoint no later than where the recovery starts")
	}
	return f, r
}

// Session 2 drops the recovery while the producer is disabled; the fact that ends the recovery
// (its channel lost, its deadline at an enabled tick, the API's refusal) is handled before or
// after the report. Either way session 2 is left a gap from where the recovery started, the
// producer is down for it, and the replacement asks from there; a report handled once the
// producer can be asked for asks at once.
func TestDiscardOrder_DropHandledAfterTheRecoveryEndedIsTheSameAsBefore(t *testing.T) {
	for _, ending := range []string{"channel lost", "timed out", "refused"} {
		for _, dropFirst := range []bool{true, false} {
			name := ending + ", the drop after"
			if dropFirst {
				name = ending + ", the drop first"
			}
			t.Run(name, func(t *testing.T) {
				f, r := olderGapClosedNewerSessionAwaited(t)
				if ending != "refused" {
					f.accept(r)
				}
				f.cat.disabled[live] = true
				drop := func() { f.m.recoveryDiscarded(sid(2), live, r.requestID) }
				if dropFirst {
					drop()
				}
				switch ending {
				case "channel lost":
					f.lost(2)
					f.reopened(2)
					delete(f.cat.disabled, live)
				case "timed out":
					delete(f.cat.disabled, live)
					if !dropFirst {
						f.runWithAlives(f.m.settings.snapshotCompleteTimeout + 10*time.Second)
						if f.inFlight(live) == r.requestID {
							t.Fatal("the recovery did not time out")
						}
					}
				case "refused":
					f.refuse(r)
					delete(f.cat.disabled, live)
				}
				if !dropFirst {
					drop()
				}
				expect(t, f.laneGap(2, live), true, "session 2's gap")
				expectTime(t, f.laneGapFrom(2, live), r.after, "where session 2's gap starts")
				if !dropFirst {
					// the producer is enabled and can be asked for: the report asks at once,
					// with no failure and no backoff, not at a later tick
					expect(t, f.inFlight(live) != 0 && f.inFlight(live) != r.requestID, true,
						"the replacement in flight at the report, before the clock moves")
					expect(t, f.m.byID[live].failures, 0, "failures in a row")
				}
				f.advance(time.Second)
				expectDown(t, f, live, true, "the live producer")
				if f.lastSnapshot(live).requestID == r.requestID {
					f.runWithAlives(2 * time.Minute)
				}
				again := f.lastSnapshot(live)
				if again.requestID == r.requestID {
					t.Fatal("no replacement was asked for")
				}
				expectTime(t, again.after, r.after, "where the replacement starts")
			})
		}
	}
}

// A session whose reset is under way has the recoveries of its producers given up and asked for
// again from the reset's gap, which starts no later than the net's recovery did: a report of what
// it dropped, handled while the reset is under way or once it is done, leaves that gap as it is.
func TestDiscardOrder_DropOfASessionBeingResetLeavesTheResetsGapWhenItIsHandled(t *testing.T) {
	for _, afterTheReset := range []bool{false, true} {
		name := "while the reset is under way"
		if afterTheReset {
			name = "once the reset is done"
		}
		t.Run(name, func(t *testing.T) {
			f := netWithResetPending(t)
			r := f.lastSnapshot(live)
			// the session's checkpoint of the live producer moves on after the net asked
			f.clock.advance(5 * time.Second)
			f.live(1, live, 0)
			f.accept(r)
			if len(f.out.resets) != 1 {
				t.Fatal("the reset was not made")
			}
			resetFrom := f.laneGapFrom(1, live)
			if resetFrom.After(r.after) {
				t.Fatal("the reset's gap starts after the net's recovery")
			}
			f.cat.disabled[live] = true
			if !afterTheReset {
				f.m.recoveryDiscarded(sid(1), live, r.requestID)
			}
			f.resetDone()
			if afterTheReset {
				f.m.recoveryDiscarded(sid(1), live, r.requestID)
			}
			expectTime(t, f.laneGapFrom(1, live), resetFrom, "where session 1's gap starts")
			expect(t, f.m.session(sid(1)).lane(live).gap.afterReset, true, "the gap's reset mark")
		})
	}
}

// Session 1's older gap starts the live recovery; session 1 closes, so it waits for session 2
// alone. The live producer is disabled, and session 2's safety net resets it for the prematch
// producer. Session 2 drops the live recovery while the reset is under way: the gap that asks
// for it again goes back to where the recovery began, and the reset's gap, from session 2's
// newer checkpoint, merges with it; the replacement asks from there once the producer is enabled.
func TestDiscardOrder_DropWhileTheSessionsResetIsUnderWayKeepsTheRecoverysStart(t *testing.T) {
	f, r := olderGapClosedNewerSessionAwaited(t)
	f.complete(f.lastSnapshot(pre), 2)
	f.cat.setDisabled(live, true)
	n := &netFeed{feed: f}
	before := n.calls()
	if n.stale(2, oldAge, 5*time.Minute, n.untilAsked(before)) < 0 {
		t.Fatal("the safety net asked for nothing")
	}
	f.accept(f.lastSnapshot(pre))
	if len(f.out.resets) != 1 || f.m.session(sid(2)).underway == 0 {
		t.Fatal("session 2's reset is not under way")
	}
	cp, _ := f.checkpoint(2, live)
	if !r.after.Before(cp) {
		t.Fatal("session 2's checkpoint is no later than where the live recovery starts")
	}
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	f.resetDone()
	expectTime(t, f.laneGapFrom(2, live), r.after, "where session 2's gap starts once the reset is done")
	f.cat.setDisabled(live, false)
	f.runWithAlives(time.Minute)
	again := f.lastSnapshot(live)
	if again.requestID == r.requestID {
		t.Fatal("the live recovery was not asked again")
	}
	expectTime(t, again.after, r.after, "where the replacement starts")
}

// A recovery times out without reaching the session; its replacement reaches the session and
// completes. A message of the first recovery the session drops only after that, while the client
// has the producer disabled, says nothing against what the session has: the replacement gave it
// the same state, later. The session is left no gap of the drop: once the producer is enabled
// it asks for the disabled period alone, from the checkpoint at the disable, not from where the
// dropped recovery began.
func TestDiscardOrder_DropOfAnEndedRecoveryAfterItsReplacementReachedTheSessionCountsNothing(t *testing.T) {
	f, r := liveRecoveryInFlight(t)
	f.accept(r)
	f.runWithAlives(f.m.settings.snapshotCompleteTimeout + 10*time.Second)
	if f.inFlight(live) == r.requestID {
		t.Fatal("the recovery did not time out")
	}
	if s := f.untilReasked(r, 2*time.Minute); s < 0 {
		t.Fatal("no replacement was asked for")
	}
	second := f.lastSnapshot(live)
	f.complete(second, 1)
	expectDown(t, f, live, false, "the live producer once the replacement completed")
	asked := len(f.snapshots(live))

	cp, _ := f.checkpoint(1, live)
	if !cp.After(r.after) {
		t.Fatal("the checkpoint is not past where the dropped recovery began")
	}
	f.cat.setDisabled(live, true)
	f.m.recoveryDiscarded(sid(1), live, r.requestID)
	expect(t, f.laneGap(1, live), false, "session 1's gap after the late drop of the ended recovery")
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	expect(t, len(f.snapshots(live)), asked+1, "recoveries of the live producer asked for: its disabled period")
	expectTime(t, f.lastSnapshot(live).after, cp, "where it starts: the checkpoint at the disable")
	f.complete(f.lastSnapshot(live), 1)
	f.runWithAlives(time.Minute)
	expectDown(t, f, live, false, "the live producer once its disabled period is recovered")
	expect(t, len(f.snapshots(live)), asked+1, "recoveries of the live producer asked for")
}

// Two sessions await the recovery and it times out reaching neither. Its replacement reaches
// session 1 alone, so what the first recovery did not deliver to session 2 still counts, and session 2 never got what the replacement sent: its drop still sends its gap back
// to where the first recovery started, to be asked for again.
func TestDiscardOrder_DropOfAnEndedRecoveryCountsForTheSessionTheReplacementDidNotReach(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	f.lost(1)
	f.runWithAlives(30 * time.Second)
	f.lost(2)
	f.reopened(1)
	f.reopened(2)
	f.alive(live)
	r := f.lastSnapshot(live)
	if f.inFlight(live) != r.requestID {
		t.Fatal("no live recovery in flight")
	}
	f.accept(r)
	f.runWithAlives(f.m.settings.snapshotCompleteTimeout + 10*time.Second)
	if f.inFlight(live) == r.requestID {
		t.Fatal("the recovery did not time out")
	}
	if s := f.untilReasked(r, 2*time.Minute); s < 0 {
		t.Fatal("no replacement was asked for")
	}
	second := f.lastSnapshot(live)
	f.accept(second)
	f.snapshotComplete(1, live, second.requestID)

	f.cat.disabled[live] = true
	if !f.laneGapFrom(2, live).After(r.after) {
		t.Fatal("session 2's gap starts no later than where the first recovery started")
	}
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	expectTime(t, f.laneGapFrom(2, live), r.after, "where session 2's gap starts after the late drop of the ended recovery")
}
