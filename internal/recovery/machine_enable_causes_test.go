package recovery

import (
	"testing"
	"time"
)

// An enabled producer whose own condition has ended comes up once the recovery of its disabled
// period completes, whichever condition put it down and however its recovery ended while the
// client had it disabled; one whose condition still holds stays down. The cases are the
// conditions that are tracked by alives, which a disabled producer's are not.

// unsubscribedWithItsRecoveryInFlight is the live producer, up, that says it is unsubscribed
// and is asked for a recovery of that gap.
func unsubscribedWithItsRecoveryInFlight(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(live)
	expectDown(t, f, live, true, "the unsubscribed live producer")
	expect(t, f.lastStatus(live).cause, causeUnsubscribed, "why it is down")
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery of the unsubscribed live producer in flight")
	}
	return f, f.lastSnapshot(live)
}

func TestUpAfterDisabled_UnsubscribedProducerWhoseRecoveryCompletedWhileDisabledIsUpOnceSubscribedAndRecovered(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	expect(t, f.inFlight(live), 0, "the live recovery in flight once complete")
	f.runWithAlives(5 * time.Second)
	expectDown(t, f, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(15 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled and subscribed again with nothing missing")
}

// Its subscribed alive arrived while it was disabled, which the machine does not read.
func TestUpAfterDisabled_UnsubscribedProducerSubscribedWhileDisabledIsUpOnceRecovered(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.alive(live)
	f.complete(r, 1)
	f.runWithAlives(5 * time.Second)
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(15 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled with nothing missing")
}

// Still unsubscribed when enabled, it is not up: its last alive the machine read said
// unsubscribed, and none it read since said otherwise, so it is never told up, not even at the
// first tick, before its next alive.
func TestUpAfterDisabled_UnsubscribedProducerStillUnsubscribedOnceEnabledStaysDown(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.runWithAlives(5 * time.Second)
	delete(f.cat.disabled, live)
	told := len(f.statusesOf(live))
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer at the first tick once enabled, its last alive unsubscribed")
	for range 60 {
		f.advance(time.Second)
		f.unsubscribed(live)
		expectDown(t, f, live, true, "the live producer that says it is unsubscribed")
	}
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("the live producer was told up (%s) while its alives said unsubscribed", c.cause)
		}
	}
}

// Neither the tick nor its first subscribed alive after it was enabled brings it up: the
// recovery of its disabled period does, once it completes.
func TestUpAfterDisabled_UnsubscribedProducerIsUpOnceItsDisabledPeriodIsRecovered(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.advance(5 * time.Second)
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer before a subscribed alive")
	f.alive(live)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer after a subscribed alive, its disabled period not recovered")
	f.recoverTheDisabledPeriod(live, asked, 1)
	expectDown(t, f, live, false, "the live producer once its disabled period is recovered")
}

// silentWithItsRecoveryInFlight is the live producer, up, that fell silent, then sent an
// alive: down for the gap, with its recovery in flight. The alive reaches the session's queue
// as well as the alive channel, as it does on the feed: a session that took nothing of the
// producer while its alives flow would be behind them, late, and owe a recovery of its own.
func silentWithItsRecoveryInFlight(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.advance(25 * time.Second)
	expectDown(t, f, live, true, "the silent live producer")
	f.alive(live)
	f.sessionAlive(1, live)
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery of the silent live producer in flight")
	}
	return f, f.lastSnapshot(live)
}

func TestUpAfterDisabled_SilentProducerDisabledBrieflyWhoseRecoveryCompletedIsUpOnceRecovered(t *testing.T) {
	f, r := silentWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.advance(5 * time.Second)
	f.complete(r, 1)
	f.advance(5 * time.Second)
	expectDown(t, f, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(15 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled and sending alives with nothing missing")
}

// The producer is silent still when it is enabled: it does not come up on a recovery that
// completed while it was disabled, and goes down again if it was brought up.
func TestUpAfterDisabled_SilentProducerStillSilentOnceEnabledIsNotUp(t *testing.T) {
	f, r := silentWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.advance(5 * time.Second)
	f.complete(r, 1)
	f.advance(5 * time.Second)
	delete(f.cat.disabled, live)
	f.advance(time.Second)
	f.advance(time.Minute)
	expectDown(t, f, live, true, "the live producer that sends no alive")
}

// spentRetriesWithTheSlowRecoveryInFlight is the live producer, up, whose recovery the API
// refused until the retries were spent: down for it, with the slow retry then in flight.
func spentRetriesWithTheSlowRecoveryInFlight(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	for range recoveryReissues + 1 {
		f.refuse(f.lastSnapshot(live))
		f.runWithAlives(30 * time.Second)
	}
	expect(t, f.lastStatus(live).cause, causeRecoveryFailed, "why it is down")
	f.runWithAlives(slowRetryInterval)
	if f.inFlight(live) == 0 {
		t.Fatal("no slow retry of the live producer in flight")
	}
	return f, f.lastSnapshot(live)
}

func TestUpAfterDisabled_ProducerDownForSpentRetriesWhoseRecoveryCompletedWhileDisabledIsUpOnceRecovered(t *testing.T) {
	f, r := spentRetriesWithTheSlowRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.runWithAlives(5 * time.Second)
	expectDown(t, f, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	f.recoverTheDisabledPeriod(live, asked, 1)
	f.runWithAlives(2 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled with nothing missing")
}

// The producer says it is unsubscribed only while it is disabled, whose alives are not read,
// and its recovery completes meanwhile. Enabled again within the maximum inactivity, nothing is
// known of it until an alive is read: it is not told up at the first tick, nor at all while
// its alives say unsubscribed, and it is up at the tick after its first subscribed alive.
func TestUpAfterDisabled_UnsubscribedOnlyWhileDisabledIsNotUpUntilAnAliveIsRead(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.unsubscribed(live) // not read: disabled
	f.complete(r, 1)
	f.advance(5 * time.Second)
	delete(f.cat.disabled, live)
	told := len(f.statusesOf(live))
	f.advance(time.Second)
	f.unsubscribed(live)
	f.advance(time.Second)
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("told up (%s) though the producer said unsubscribed while it was disabled", c.cause)
		}
	}
	expectDown(t, f, live, true, "the live producer whose alives say unsubscribed")
}

// Enabled again and subscribed all along, it is asked for its disabled period at the first tick
// that sees the enable, its last alive being recent, and is up once that recovery completes.
func TestUpAfterDisabled_SubscribedProducerIsUpOnceItsDisabledPeriodIsRecovered(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.advance(2 * time.Second)
	delete(f.cat.disabled, live)
	asked := len(f.snapshots(live))
	f.advance(time.Second)
	expectCalls(t, f, live, asked+1, "at the tick that sees the enable")
	expectDown(t, f, live, true, "the live producer with the recovery of its disabled period in flight")
	f.alive(live)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer at the tick after its alive, the recovery in flight")
	f.recoverTheDisabledPeriod(live, asked, 1)
	expectDown(t, f, live, false, "the live producer once the recovery completed")
}

// The only thing that sees the producer disabled is its recovery completing (the completion
// cannot bring a disabled producer up), and the client enables it again before the next tick:
// no tick brings the producer up, nor an alive read since, before the recovery of the disabled
// period completes; that completion does, once.
func TestUpAfterDisabled_CompletionSeenWhileDisabledAndEnabledBeforeTheTickWaitsForTheDisabledPeriod(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.setDisabled(live, true)
	f.complete(r, 1)
	f.cat.setDisabled(live, false)
	told := len(f.statusesOf(live))
	ups := func() int {
		n := 0
		for _, c := range f.statusesOf(live)[told:] {
			if !c.down {
				n++
			}
		}
		return n
	}
	for tick := 1; tick <= 5; tick++ {
		f.advance(time.Second)
		if n := ups(); n != 0 {
			t.Fatalf("told up at tick %d after the enabling, before an alive was read since", tick)
		}
	}
	f.alive(live)
	f.advance(time.Second)
	expect(t, ups(), 0, "times told up after the first alive since the enabling")
	f.complete(f.lastSnapshot(live), 1)
	f.advance(time.Second)
	expect(t, ups(), 1, "times told up once the recovery of the disabled period completed")
}

// An alive received before the client disabled and enabled the producer again, and handled
// after (the actor was behind), is of an earlier enable epoch: it does not let the tick bring the
// producer up, though nothing is missing. The recovery of the disabled period completes on a
// reading of the state that fails, which tells nothing up, and leaves the producer down with no
// gap and no recovery in flight; once the state is read again, the tick goes by the last alive
// alone, and that one is of the earlier epoch. An alive of the current epoch brings it up.
func TestUpAfterDisabled_AliveReceivedBeforeADisablingAndHandledAfterItDoesNotCount(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	received := f.cat.enableEpoch(live)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.alive(live)
	d := f.lastSnapshot(live)
	f.m.aliveOfEpoch(live, f.now(), f.now(), f.stamp(), true, received)
	f.cat.unreadable = map[int]bool{live: true}
	f.complete(d, 1)
	delete(f.cat.unreadable, live)
	if tr := f.m.byID[live]; !tr.down || tr.active != nil || f.m.hasDownGaps(tr) {
		t.Fatalf("the live producer after the completion read nothing: down %v, a recovery in flight %v, gaps open %v",
			tr.down, tr.active != nil, f.m.hasDownGaps(tr))
	}
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer at the tick, its last alive of an earlier epoch")
	f.alive(live)
	f.advance(time.Second)
	expectDown(t, f, live, false, "the live producer at the tick after an alive of its epoch")
	expectCalls(t, f, live, 2, "recoveries: the first and the disabled period's")
}

// An unsubscribed alive received before the client disabled and enabled the producer twice,
// and handled after (the actor was behind), opens the producer's gap from its last subscribed
// alive all the same: the enable epoch tells a subscribed alive of an earlier epoch from one of
// this, and no number of changes since makes an unsubscribed one count for less. The recovery
// asks from that alive, before the session's checkpoint, which the disabled periods' gaps start
// from.
func TestDisabledPeriod_AnUnsubscribedAliveReceivedBeforeSeveralChangesAndHandledAfterThemOpensTheGapFromTheLastSubscribedAlive(t *testing.T) {
	f, cp := disabledPeriodFeed(t)
	safe := f.m.byID[live].safePoint
	expect(t, cp.After(safe), true, "the checkpoint is past the last subscribed alive")
	received := f.cat.enableEpoch(live)
	for range 2 {
		f.cat.setDisabled(live, true)
		f.clock.advance(time.Second)
		f.cat.setDisabled(live, false)
		f.clock.advance(time.Second)
	}
	expect(t, f.cat.enableEpoch(live), received+4, "enable epoch changes since the alive")
	f.m.aliveOfEpoch(live, f.now(), f.now(), f.stamp(), false, received)
	g := f.m.byID[live].gap
	if g == nil {
		t.Fatal("the unsubscribed alive opened no gap of the producer's")
	}
	expectTime(t, g.from, safe, "the producer's gap starts at the last subscribed alive")
	expectCalls(t, f, live, 2, "recoveries: the first and the one of the gaps")
	expectTime(t, f.lastSnapshot(live).after, safe, "the recovery starts at the last subscribed alive")
}
