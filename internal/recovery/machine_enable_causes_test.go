package recovery

import (
	"testing"
	"time"
)

// An enabled producer with nothing missing whose own condition has ended comes up, whichever
// condition put it down and however its recovery ended while the client had it disabled; one
// whose condition still holds stays down. The cases are the conditions that are tracked by
// alives, which a disabled producer's are not.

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

func TestUpAfterDisabled_UnsubscribedProducerWhoseRecoveryCompletedWhileDisabledIsUpOnceSubscribedAndEnabled(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	expect(t, f.inFlight(live), 0, "the live recovery in flight once complete")
	f.runWithAlives(5 * time.Second)
	expectDown(t, f, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
	f.runWithAlives(15 * time.Minute)
	expectDown(t, f, live, false, "the live producer enabled and subscribed again with nothing missing")
}

// Its subscribed alive arrived while it was disabled, which the machine does not read.
func TestUpAfterDisabled_UnsubscribedProducerSubscribedWhileDisabledIsUpOnceEnabled(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.alive(live)
	f.complete(r, 1)
	f.runWithAlives(5 * time.Second)
	delete(f.cat.disabled, live)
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

// The first subscribed alive after it was enabled is what brings it up.
func TestUpAfterDisabled_UnsubscribedProducerIsUpAtTheTickAfterItsFirstSubscribedAlive(t *testing.T) {
	f, r := unsubscribedWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.advance(5 * time.Second)
	delete(f.cat.disabled, live)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer before a subscribed alive")
	f.alive(live)
	f.advance(time.Second)
	expectDown(t, f, live, false, "the live producer after a subscribed alive, with nothing missing")
}

// silentWithItsRecoveryInFlight is the live producer, up, that fell silent, then sent an
// alive: down for the gap, with its recovery in flight.
func silentWithItsRecoveryInFlight(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.advance(25 * time.Second)
	expectDown(t, f, live, true, "the silent live producer")
	f.alive(live)
	if f.inFlight(live) == 0 {
		t.Fatal("no recovery of the silent live producer in flight")
	}
	return f, f.lastSnapshot(live)
}

func TestUpAfterDisabled_SilentProducerDisabledBrieflyWhoseRecoveryCompletedIsUpOnceEnabled(t *testing.T) {
	f, r := silentWithItsRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.advance(5 * time.Second)
	f.complete(r, 1)
	f.advance(5 * time.Second)
	expectDown(t, f, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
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
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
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

func TestUpAfterDisabled_ProducerDownForSpentRetriesWhoseRecoveryCompletedWhileDisabledIsUpOnceEnabled(t *testing.T) {
	f, r := spentRetriesWithTheSlowRecoveryInFlight(t)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.runWithAlives(5 * time.Second)
	expectDown(t, f, live, true, "the live producer, disabled")
	delete(f.cat.disabled, live)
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
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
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

// Enabled again with nothing missing and subscribed all along, it is up at the tick after the
// first alive read since: at most an alive interval and a tick after the enabling.
func TestUpAfterDisabled_SubscribedProducerIsUpAtTheTickAfterTheFirstAliveSinceTheEnabling(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.complete(r, 1)
	f.advance(2 * time.Second)
	delete(f.cat.disabled, live)
	f.advance(time.Second)
	expectDown(t, f, live, true, "the live producer before an alive is read since the enabling")
	f.alive(live)
	f.advance(time.Second)
	expectDown(t, f, live, false, "the live producer at the tick after its alive")
}

// Enabled throughout, the producer says unsubscribed; its recovery is asked and completes
// before the next alive. The completion does not tell it up while the last alive said
// unsubscribed; the tick after a subscribed alive does.
func TestUpAfterDisabled_RecoveryCompletingWhileTheLastAliveSaidUnsubscribedDoesNotBringItUp(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.unsubscribed(live)
	told := len(f.statusesOf(live))
	f.complete(f.lastSnapshot(live), 1)
	f.advance(time.Second)
	for _, c := range f.statusesOf(live)[told:] {
		if !c.down {
			t.Fatalf("told up (%s) while the last alive said unsubscribed", c.cause)
		}
	}
	f.alive(live)
	f.advance(time.Second)
	expectDown(t, f, live, false, "the live producer at the tick after a subscribed alive")
}

// Disabled and enabled again between two ticks, with an alive that said unsubscribed in
// between, which was not read: the recovery that completes next does not tell it up.
func TestUpAfterDisabled_AliveNotReadBetweenTwoTicksLeavesItsSubscriptionUnknown(t *testing.T) {
	f := upWith(t, all)
	f.runWithAlives(30 * time.Second)
	f.m.channelLost(sid(1))
	f.m.channelReopened(sid(1))
	f.alive(live)
	r := f.lastSnapshot(live)
	f.cat.disabled[live] = true
	f.unsubscribed(live) // not read: disabled
	delete(f.cat.disabled, live)
	f.complete(r, 1)
	expectDown(t, f, live, true, "the live producer whose last alive was not read")
}
