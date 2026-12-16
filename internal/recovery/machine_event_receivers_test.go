package recovery

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// An event recovery waits only for the sessions that can receive its event: those with a lane
// of its producer that are not bound to other events. A session of the specified-events
// interest receives only its events; a session of any other interest receives its producers
// whole, whatever events it carries.

var specified = types.SpecifiedMatchesOnlyMessageInterest

func eventSet(ns ...int) map[types.URN]struct{} {
	out := make(map[types.URN]struct{}, len(ns))
	for _, n := range ns {
		out[matchN(n)] = struct{}{}
	}
	return out
}

// openBound opens session n as the transport does (not bound until its queue is), with the
// interest and the events it is bound to.
func (f *feed) openBound(n int, interest types.MessageInterest, events map[types.URN]struct{}) {
	f.opened = append(f.opened, n)
	f.m.sessionOpeningFor(sid(n), interest, events, f.stamp(), f.cat.registration())
	f.m.channelReopened(sid(n), f.gen(n))
}

// openFor opens session n bound to the matches ns only.
func (f *feed) openFor(n int, ns ...int) { f.openBound(n, specified, eventSet(ns...)) }

// bothSessions is a started feed with session 1 bound to match 1 and session 2 to match 2.
func bothSessions(t *testing.T) *feed {
	t.Helper()
	f := newFeed(t)
	f.openFor(1, 1)
	f.openFor(2, 2)
	f.startFeed()
	return f
}

func (f *feed) heldOf(id int) *eventActive {
	f.t.Helper()
	e := f.m.eventRecoveries[id]
	if e == nil {
		f.t.Fatalf("event recovery %d is not in flight", id)
	}
	return e
}

func (f *feed) expectAwaited(id int, sessions ...int) {
	f.t.Helper()
	e := f.heldOf(id)
	expect(f.t, len(e.awaited), len(sessions), "sessions awaited")
	for _, n := range sessions {
		if !e.awaited[sid(n)] {
			f.t.Fatalf("session %d is not awaited by event recovery %d", n, id)
		}
	}
}

// ---- the request

// Table row: request, no receiver.
func TestEventReceivers_EventNoSessionReceivesIsRefusedBeforeAnyRequest(t *testing.T) {
	f := newFeed(t)
	f.openFor(1, 2)
	f.openFor(2, 3)
	f.startFeed()
	f.logs.take()
	id, err := f.askEvent(live, 1, false)
	if !errors.Is(err, ErrNoEventReceiver) || id != 0 {
		t.Fatalf("id, err = %d, %v, want 0 and ErrNoEventReceiver", id, err)
	}
	expect(t, len(f.eventsAsked()), 0, "requests sent")
	expect(t, f.m.counters.eventRequested, 0, "requests counted")
	expect(t, f.m.counters.eventRefused, 1, "refused")
	expect(t, f.m.pendingEvents(live), 0, "slots taken")
	f.expectNoEventState()
	warns := 0
	for _, l := range f.logs.take() {
		if strings.HasPrefix(l, "WARN") && strings.Contains(l, "od:match:1") {
			warns++
		}
	}
	expect(t, warns, 1, "warnings that name the event")
}

// The warning is the first refusal's, then one in a thousand: a flood of refusals does not
// flood the log, and the refusals take no slot of the producer.
func TestEventReceivers_RefusalsAreWarnedOfOnceAndTakeNoSlot(t *testing.T) {
	f := bothSessions(t)
	f.logs.take()
	for range 5 {
		if _, err := f.askEvent(live, 3, false); !errors.Is(err, ErrNoEventReceiver) {
			t.Fatalf("err = %v", err)
		}
	}
	warns := 0
	for _, l := range f.logs.take() {
		if strings.HasPrefix(l, "WARN") {
			warns++
		}
	}
	expect(t, warns, 1, "warnings for five refusals")
	expect(t, f.m.counters.eventRefused, 5, "refused")
	for n := 1; n <= maxPendingEventRecoveries; n++ {
		f.openFor(100+n, n)
	}
	for n := 1; n <= maxPendingEventRecoveries; n++ {
		if _, err := f.askEvent(live, n, false); err != nil {
			t.Fatalf("event recovery %d refused after the refusals: %v", n, err)
		}
	}
}

// The filter counts only for the specified-events interest: a session of another interest
// that carries events receives the producer whole.
func TestEventReceivers_FilterOfASessionOfAnotherInterestDoesNotNarrowIt(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, all, eventSet(2))
	f.openFor(2, 3)
	f.startFeed()
	id := f.event(live, 1)
	f.expectAwaited(id, 1)
}

// The match is on the type and the number of the event, as the API resolves it.
func TestEventReceivers_EventIsMatchedByTypeAndId(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{
		{Prefix: "od", Type: "match", ID: 7}: {},
	})
	f.startFeed()
	for _, other := range []types.URN{
		{Prefix: "od", Type: "match", ID: 8},
		{Prefix: "od", Type: "stage", ID: 7},
	} {
		if _, err := f.m.recoverEvent(live, other, false); !errors.Is(err, ErrNoEventReceiver) {
			t.Fatalf("%s: err = %v, want ErrNoEventReceiver", other.ToString(), err)
		}
	}
	if _, err := f.m.recoverEvent(live, types.URN{Prefix: "od", Type: "match", ID: 7}, false); err != nil {
		t.Fatalf("the bound event refused: %v", err)
	}
}

// The recovery API resolves the requested event to its canonical replay key: prefix "od",
// "competitor" read as "tournament", the same number. The replay is published only under that
// key, so a session bound to the canonical key receives it whatever spelling was asked for,
// while a session bound under any other spelling is no receiver and gets ErrNoEventReceiver.
func TestEventReceivers_EventIsMatchedByCanonicalKeyAgainstLiteralBinding(t *testing.T) {
	tournament := types.URN{Prefix: "od", Type: "tournament", ID: 7}
	// (c) a canonical subscription receives the request under any spelling of the event
	for _, ask := range []types.URN{
		{Prefix: "od", Type: "competitor", ID: 7},
		{Prefix: "xx", Type: "tournament", ID: 7},
		{Prefix: "xx", Type: "competitor", ID: 7},
	} {
		f := newFeed(t)
		f.openBound(1, specified, map[types.URN]struct{}{tournament: {}})
		f.startFeed()
		id, err := f.m.recoverEvent(live, ask, false)
		if err != nil {
			t.Fatalf("%s refused: %v", ask.ToString(), err)
		}
		f.expectAwaited(id, 1)
	}
	// (a) a subscription bound to another spelling receives no replay: no receiver
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{{Prefix: "xx", Type: "competitor", ID: 7}: {}})
	f.startFeed()
	if _, err := f.m.recoverEvent(live, tournament, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("bound xx:competitor:7, asked od:tournament:7: err = %v, want ErrNoEventReceiver", err)
	}
	// (b) the same alias on both sides is still not the canonical key
	if _, err := f.m.recoverEvent(live, types.URN{Prefix: "xx", Type: "competitor", ID: 7}, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("bound and asked xx:competitor:7: err = %v, want ErrNoEventReceiver", err)
	}
	// a different number or another type is still another event
	for _, other := range []types.URN{
		{Prefix: "od", Type: "competitor", ID: 8},
		{Prefix: "od", Type: "match", ID: 7},
		{Prefix: "od", Type: "player", ID: 7},
	} {
		f2 := newFeed(t)
		f2.openBound(1, specified, map[types.URN]struct{}{tournament: {}})
		f2.startFeed()
		if _, err := f2.m.recoverEvent(live, other, false); !errors.Is(err, ErrNoEventReceiver) {
			t.Fatalf("%s: err = %v, want ErrNoEventReceiver", other.ToString(), err)
		}
	}
}

// A subscription bound to the same type and number under another prefix is no receiver of
// the canonical key: the binding is literal.
func TestEventReceivers_PrefixOnlyDifferenceIsNoReceiver(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{{Prefix: "xx", Type: "tournament", ID: 7}: {}})
	f.startFeed()
	if _, err := f.m.recoverEvent(live, types.URN{Prefix: "od", Type: "tournament", ID: 7}, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("bound xx:tournament:7, asked od:tournament:7: err = %v, want ErrNoEventReceiver", err)
	}
	expect(t, len(f.eventsAsked()), 0, "requests sent")
}

// A subscription bound to od:competitor:7 is no receiver of od:tournament:7: the requested
// key is canonical, the binding literal.
func TestEventReceivers_CompetitorBindingIsNoReceiverForTournamentRequest(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{{Prefix: "od", Type: "competitor", ID: 7}: {}})
	f.startFeed()
	if _, err := f.m.recoverEvent(live, types.URN{Prefix: "od", Type: "tournament", ID: 7}, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("bound od:competitor:7, asked od:tournament:7: err = %v, want ErrNoEventReceiver", err)
	}
	expect(t, len(f.eventsAsked()), 0, "requests sent")
}

// An alias-bound session beside a canonically bound one: only the canonical one is awaited.
func TestEventReceivers_OnlyTheCanonicallyBoundSessionIsAwaited(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{{Prefix: "xx", Type: "competitor", ID: 7}: {}})
	f.openBound(2, specified, map[types.URN]struct{}{{Prefix: "od", Type: "tournament", ID: 7}: {}})
	f.startFeed()
	id, err := f.m.recoverEvent(live, types.URN{Prefix: "od", Type: "tournament", ID: 7}, false)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	f.expectAwaited(id, 2)
}

// (d) a match subscription and request under the same canonical key are unchanged.
func TestEventReceivers_MatchEventUnchanged(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{{Prefix: "od", Type: "match", ID: 5}: {}})
	f.startFeed()
	id, err := f.m.recoverEvent(live, types.URN{Prefix: "od", Type: "match", ID: 5}, false)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	f.expectAwaited(id, 1)
}

// With an all-interest session beside, a competitor id asked for as the tournament the other
// session is bound to is awaited by both: the filtered queue holds the replay.
func TestEventReceivers_CompetitorAskedForIsAwaitedByTheSessionBoundToTheTournament(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, specified, map[types.URN]struct{}{{Prefix: "od", Type: "tournament", ID: 7}: {}})
	f.openBound(2, types.AllMessageInterest, nil)
	f.startFeed()
	id, err := f.m.recoverEvent(live, types.URN{Prefix: "od", Type: "competitor", ID: 7}, false)
	if err != nil {
		t.Fatal(err)
	}
	f.expectAwaited(id, 1, 2)
	f.snapshotComplete(2, live, id)
	f.expectNotEnded(id)
	f.snapshotComplete(1, live, id)
	f.expectEnded(id, completed)
}

// No receiver is refused before the cap on pending recoveries is looked at: at the cap, an
// event nobody receives is still ErrNoEventReceiver, and one a session receives is not.
func TestEventReceivers_NoReceiverIsRefusedBeforeThePendingCap(t *testing.T) {
	f := newFeed(t)
	for n := 1; n <= maxPendingEventRecoveries; n++ {
		f.openFor(100+n, n)
	}
	f.startFeed()
	for n := 1; n <= maxPendingEventRecoveries; n++ {
		f.event(live, n)
	}
	expect(t, f.m.pendingEvents(live), maxPendingEventRecoveries, "pending")
	if _, err := f.askEvent(live, maxPendingEventRecoveries+1, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("err = %v, want ErrNoEventReceiver at the cap", err)
	}
	f.openFor(500, maxPendingEventRecoveries+2)
	if _, err := f.askEvent(live, maxPendingEventRecoveries+2, false); !errors.Is(err, ErrTooManyPendingEventRecoveries) {
		t.Fatalf("err = %v, want ErrTooManyPendingEventRecoveries for an event a session receives", err)
	}
}

// Only the producers a session has a lane of count: a prematch-only session bound to the
// event does not receive the live producer's.
func TestEventReceivers_SessionWithNoLaneOfTheProducerIsNoReceiver(t *testing.T) {
	f := newFeed(t)
	f.openBound(1, prematch, nil)
	f.openFor(2, 1)
	f.startFeed()
	id := f.event(live, 1)
	f.expectAwaited(id, 2)
}

// ---- deferral

// Table row: request, a receiver's channel lost or reset: deferred as today; a non-receiver's
// does not defer.
func TestEventReceivers_LostChannelOfANonReceiverDoesNotDeferTheRequest(t *testing.T) {
	f := bothSessions(t)
	f.lost(2)
	id := f.event(live, 1)
	expect(t, len(f.eventsAsked()), 1, "requests sent")
	f.expectAwaited(id, 1)
	f.expectNotEnded(id)
}

func TestEventReceivers_LostChannelOfAReceiverDefersTheRequestUntilItIsBack(t *testing.T) {
	f := bothSessions(t)
	f.lost(1)
	id := f.event(live, 1)
	expect(t, len(f.eventsAsked()), 0, "requests sent while the receiver's channel is lost")
	expect(t, len(f.m.deferred), 1, "deferred")
	f.reopened(1)
	expect(t, len(f.eventsAsked()), 1, "requests sent once it is back")
	f.expectAwaited(id, 1)
}

// A release looks at receivers only: the non-receiver's channel is still lost when the
// receiver's is back.
func TestEventReceivers_DeferredRequestIsReleasedWhileANonReceiversChannelIsStillLost(t *testing.T) {
	f := bothSessions(t)
	f.lost(1)
	f.lost(2)
	id := f.event(live, 1)
	f.reopened(1)
	expect(t, len(f.eventsAsked()), 1, "requests sent")
	f.expectAwaited(id, 1)
}

// A session opened while the request is deferred is counted at the release.
func TestEventReceivers_SessionOpenedWhileDeferredIsAwaitedAtTheRelease(t *testing.T) {
	f := bothSessions(t)
	f.lost(1)
	id := f.event(live, 1)
	f.openFor(3, 1)
	f.reopened(1)
	f.expectAwaited(id, 1, 3)
}

// A session opened after the request went out is not added to it.
func TestEventReceivers_SessionOpenedAfterTheRequestWentOutIsNotAwaited(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.openFor(3, 1)
	f.expectAwaited(id, 1)
	f.acceptEvent(id)
	f.snapshotComplete(1, live, id)
	f.expectEnded(id, completed)
}

// The sessions that received the event are gone when the deferred request is released:
// nothing it sends would reach one, and it ends failed, with nothing sent.
func TestEventReceivers_DeferredRequestWhoseReceiversAreGoneEndsFailedAndIsNotSent(t *testing.T) {
	f := bothSessions(t)
	f.lost(1)
	id := f.event(live, 1)
	f.close(1)
	end := f.expectEnded(id, failedEnd)
	if !errors.Is(end.err, errNoReceiver) {
		t.Fatalf("reason: %v", end.err)
	}
	expect(t, len(f.eventsAsked()), 0, "requests sent")
	f.expectNoEventState()
}

// ---- the marker

// Table rows: marker of a non-member, before or after the API's answer, once or twice,
// ignored; of the last awaited member, completes once.
func TestEventReceivers_MarkerOfANonMemberIsIgnoredBeforeAndAfterTheAnswer(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.snapshotComplete(2, live, id)
	f.snapshotCompleteReceived(2, live, id)
	f.expectNotEnded(id)
	expect(t, f.heldOf(id).accepted, false, "accepted by a non-member's marker")
	f.acceptEvent(id)
	f.snapshotComplete(2, live, id)
	f.expectNotEnded(id)
	f.snapshotComplete(1, live, id)
	f.expectEnded(id, completed)
	f.snapshotComplete(2, live, id)
	f.snapshotComplete(1, live, id)
	expect(t, len(f.out.outcomes), 1, "outcomes")
	f.expectNoEventState()
}

// A member's marker after the recovery failed or timed out ends nothing more.
func TestEventReceivers_MemberMarkerAfterTheEndIsIgnored(t *testing.T) {
	f := bothSessions(t)
	failed := f.event(live, 1)
	f.refuseEvent(failed)
	f.snapshotComplete(1, live, failed)
	f.expectEnded(failed, failedEnd)

	f2 := bothSessions(t)
	late := f2.event(live, 1)
	f2.advance(6*time.Hour + time.Second)
	f2.snapshotComplete(1, live, late)
	f2.expectEnded(late, timedOut)
}

// Table row: API answer refused: as today, once, whoever else is open.
func TestEventReceivers_RefusalByTheApiEndsItOnceAndCountsIt(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.refuseEvent(id)
	end := f.expectEnded(id, failedEnd)
	if end.err == nil || !strings.Contains(end.err.Error(), "the API did not accept it") {
		t.Fatalf("reason: %v", end.err)
	}
	expect(t, f.m.counters.eventRefused, 1, "refused")
	f.snapshotComplete(2, live, id)
	expect(t, len(f.out.outcomes), 1, "outcomes")
	f.expectNoEventState()
}

// ---- lost queue, reset

// Table row: lost queue or reset: a member's gives it up as today, a non-member's does
// nothing.
func TestEventReceivers_LostQueueOfANonMemberDoesNotGiveItUp(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.acceptEvent(id)
	f.lost(2)
	f.reopened(2)
	f.expectNotEnded(id)
	f.snapshotComplete(1, live, id)
	f.expectEnded(id, completed)
}

func TestEventReceivers_LostQueueOfAMemberGivesItUp(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.acceptEvent(id)
	f.lost(1)
	end := f.expectEnded(id, failedEnd)
	if !errors.Is(end.err, errLostQueue) {
		t.Fatalf("reason: %v", end.err)
	}
}

// ---- the last receiver leaves

// Table row: session closed, the last receiver, before or after the API's answer: failed, with
// its own reason, once, and nothing is tracked.
func TestEventReceivers_LastReceiverClosingBeforeTheAnswerEndsItAtOnce(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.close(1)
	f.expectNotAwaited(id)
	f.expectNoEventState()
	f.acceptEvent(id)
	f.refuseEvent(id)
	expect(t, len(f.out.outcomes), 1, "outcomes")
}

func TestEventReceivers_LastReceiverClosingAfterTheAnswerEndsItAtOnce(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.acceptEvent(id)
	f.close(2)
	f.expectNotEnded(id)
	f.close(1)
	f.expectNotAwaited(id)
	expect(t, len(f.out.outcomes), 1, "outcomes")
	f.expectNoEventState()
}

// One that a member already took, and settled through, stays completed when the others leave.
func TestEventReceivers_RecoveryAMemberTookStaysCompletedWhenTheLastReceiverLeaves(t *testing.T) {
	f := newFeed(t)
	f.openFor(1, 1)
	f.openFor(2, 1)
	f.startFeed()
	id := f.event(live, 1)
	f.acceptEvent(id)
	f.snapshotComplete(1, live, id)
	f.close(1)
	f.expectNotEnded(id)
	f.close(2)
	f.expectEnded(id, completed)
}

// ---- the deadline

// Table row: timeout: a member's missing marker times it out as today; nothing of a
// non-member refreshes the deadline.
func TestEventReceivers_TrafficOfANonMemberDoesNotRefreshTheDeadline(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.acceptEvent(id)
	timeout := f.m.settings.snapshotCompleteTimeout
	f.advance(timeout - time.Second)
	f.processed(2, live, f.now(), id)
	f.snapshotCompleteReceived(2, live, id)
	f.advance(2 * time.Second)
	end := f.expectEnded(id, timedOut)
	if !strings.Contains(end.err.Error(), timeout.String()) {
		t.Fatalf("reason: %v", end.err)
	}
}

func TestEventReceivers_TrafficOfAMemberRefreshesTheDeadline(t *testing.T) {
	f := bothSessions(t)
	id := f.event(live, 1)
	f.acceptEvent(id)
	timeout := f.m.settings.snapshotCompleteTimeout
	f.advance(timeout - time.Second)
	f.processed(1, live, f.now(), id)
	f.advance(2 * time.Second)
	f.expectNotEnded(id)
}

func (f *feed) warnsOf(sub string) int {
	n := 0
	for _, l := range f.logs.take() {
		if strings.HasPrefix(l, "WARN") && strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// The first no-receiver refusal is warned of, whatever refused before it for another cause.
func TestEventReceivers_FirstNoReceiverRefusalWarnsAfterAnotherRefusal(t *testing.T) {
	f := bothSessions(t)
	f.connectionDown()
	if _, err := f.askEvent(live, 1, false); !errors.Is(err, errEventRecoveryConnectionDown) {
		t.Fatalf("setup: %v", err)
	}
	f.m.connectionUp()
	f.logs.take()
	if _, err := f.askEvent(live, 9, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("err = %v", err)
	}
	expect(t, f.warnsOf("no session receives it"), 1, "warnings for the first no-receiver refusal")
	expect(t, f.m.counters.eventNoReceiver, 1, "no-receiver refusals")
	expect(t, f.m.counters.eventRefused, 2, "refusals of every cause")
}

// A refusal of another cause after a no-receiver refusal neither takes the no-receiver
// warning slot nor changes the count its text carries.
func TestEventReceivers_OtherRefusalDoesNotTakeTheNoReceiverWarningSlot(t *testing.T) {
	f := bothSessions(t)
	f.logs.take()
	if _, err := f.askEvent(live, 9, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("err = %v", err)
	}
	expect(t, f.warnsOf("no session receives it"), 1, "warnings for the first no-receiver refusal")
	f.connectionDown()
	for n := 1; n <= 3; n++ {
		if _, err := f.askEvent(live, n, false); !errors.Is(err, errEventRecoveryConnectionDown) {
			t.Fatalf("err = %v", err)
		}
	}
	f.m.connectionUp()
	if _, err := f.askEvent(live, 9, false); !errors.Is(err, ErrNoEventReceiver) {
		t.Fatalf("err = %v", err)
	}
	expect(t, f.warnsOf("no session receives it"), 0, "warnings for the second no-receiver refusal")
	expect(t, f.m.counters.eventNoReceiver, 2, "no-receiver refusals")
	expect(t, f.m.counters.eventRefused, 5, "refusals of every cause")
}

// ---- a session that dropped it closes

// Two receivers await an unanswered event recovery; one drops its replay (the producer is
// disabled), and closes. With the other's close nobody is left that could still be answered:
// it ends at once, for the drop. The close order, and a marker or the API's answer, change
// when it ends, not how.
func TestEventReceivers_ClosedSessionThatDroppedItIsNoReasonToWaitForTheAnswer(t *testing.T) {
	for _, dropperFirst := range []bool{true, false} {
		for _, then := range []string{"nothing", "marker", "answer"} {
			name := "other closes first"
			if dropperFirst {
				name = "dropper closes first"
			}
			t.Run(name+"/"+then, func(t *testing.T) {
				f := newFeed(t)
				f.open(1, all)
				f.open(2, all)
				f.startFeed()
				id := f.event(live, 1)
				f.cat.disabled[live] = true
				f.m.recoveryDiscarded(sid(1), live, id)
				f.expectNotEnded(id)
				switch then {
				case "marker":
					// the dropper's marker says the API took it: nothing awaited, nobody open
					// that could be answered once the last closes
					f.snapshotComplete(1, live, id)
				case "answer":
					f.acceptEvent(id)
				}
				first, second := 2, 1
				if dropperFirst {
					first, second = 1, 2
				}
				f.close(first)
				if then == "nothing" && !dropperFirst {
					// the dropper is still open: its marker or the answer may come
					f.expectNotEnded(id)
				}
				f.close(second)
				end := f.expectEnded(id, failedEnd)
				if !errors.Is(end.err, errDiscarded) {
					t.Fatalf("event recovery %d failed for %v, want %v", id, end.err, errDiscarded)
				}
				f.expectNoEventState()
				f.acceptEvent(id)
				expect(t, len(f.out.outcomes), 1, "outcomes")
			})
		}
	}
}

// A receiver left open keeps the unanswered recovery pending when the dropper closes: only the
// last close ends it.
func TestEventReceivers_DropperClosingWithAReceiverLeftKeepsItPending(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	id := f.event(live, 1)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(1), live, id)
	f.close(1)
	f.expectNotEnded(id)
	f.snapshotComplete(2, live, id)
	f.expectEnded(id, completed)
}
