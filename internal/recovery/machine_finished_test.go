package recovery

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// What the machine tells the sessions about the end of a recovery (RequestEnd): the
// sessions that awaited it, with how it ended. It is what the client turns into the
// markers behind the replay messages.

func (f *feed) expectFinished(n int) RequestEnd {
	f.t.Helper()
	if len(f.out.finishes) != n {
		f.t.Fatalf("finished: %d, want %d: %+v", len(f.out.finishes), n, f.out.finishes)
	}
	return f.out.finishes[n-1]
}

func sessionsOf(ns ...int) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ns))
	for _, n := range ns {
		out = append(out, sid(n))
	}
	return out
}

func expectToldSessions(t *testing.T, got []uuid.UUID, want ...int) {
	t.Helper()
	w := sessionsOf(want...)
	if len(got) != len(w) {
		t.Fatalf("sessions = %v, want %v", got, w)
	}
	for i := range w {
		if got[i] != w[i] {
			t.Fatalf("sessions = %v, want %v", got, w)
		}
	}
}

// The producer's snapshot recovery completes for every session that awaited it, and is
// told once, when the last of them took the snapshot_complete.
func TestMachineFinished_SnapshotRecoveryCompletedIsToldToEveryAwaitedSession(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	expect(t, len(f.out.finishes), 0, "told before the last session took it")
	f.snapshotComplete(2, pre, r.requestID)
	e := f.expectFinished(1)
	expect(t, e.RequestID, r.requestID, "request")
	expect(t, e.ProducerID, pre, "producer")
	expect(t, e.Event, false, "event")
	expect(t, e.Completed, true, "completed")
	expectToldSessions(t, e.Sessions, 1, 2)
}

// A session of an interest that does not receive the producer is not told of its recovery.
func TestMachineFinished_SessionWithoutTheProducerIsNotTold(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, prematch)
	f.startFeed()
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.snapshotComplete(1, live, id)
	e := f.expectFinished(1)
	expectToldSessions(t, e.Sessions, 1)
}

func TestMachineFinished_EventRecoveryCompletedIsToldToEveryAwaitedSession(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, liveOnly)
	f.startFeed()
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.snapshotComplete(2, live, id)
	expect(t, len(f.out.finishes), 0, "told before the last session took it")
	f.snapshotComplete(1, live, id)
	e := f.expectFinished(1)
	expect(t, e.RequestID, id, "request")
	expect(t, e.Event, true, "event")
	expect(t, e.Completed, true, "completed")
	expectToldSessions(t, e.Sessions, 1, 2)
	f.snapshotComplete(1, live, id) // a repeat: nothing more
	f.expectFinished(1)
}

// A refusal, a deadline and a lost queue each end the recovery failed, for the sessions
// that still awaited it, those that already took the snapshot_complete included.
func TestMachineFinished_EventRecoveryThatFailsIsToldAsFailedToTheSessionsThatAwaitedIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	refused := f.event(live, 1)
	f.refuseEvent(refused)
	e := f.expectFinished(1)
	expect(t, e.RequestID, refused, "refused request")
	expect(t, e.Completed, false, "completed")
	expect(t, e.Event, true, "event")
	expectToldSessions(t, e.Sessions, 1, 2)

	timed := f.event(live, 2)
	f.acceptEvent(timed)
	f.snapshotComplete(1, live, timed)
	f.advance(f.m.settings.snapshotCompleteTimeout + 2*time.Second)
	e = f.expectFinished(2)
	expect(t, e.RequestID, timed, "timed out request")
	expect(t, e.Completed, false, "completed")
	expectToldSessions(t, e.Sessions, 1, 2)

	lost := f.event(live, 3)
	f.acceptEvent(lost)
	f.lost(2)
	e = f.expectFinished(3)
	expect(t, e.RequestID, lost, "lost request")
	expect(t, e.Completed, false, "completed")
	expectToldSessions(t, e.Sessions, 1, 2)
}

// A snapshot recovery the API refused is told as failed to the sessions that awaited it.
func TestMachineFinished_SnapshotRecoveryTheApiRefusedIsToldAsFailed(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.refuse(r)
	e := f.expectFinished(1)
	expect(t, e.RequestID, r.requestID, "request")
	expect(t, e.Event, false, "event")
	expect(t, e.Completed, false, "completed")
	expectToldSessions(t, e.Sessions, 1)
}

// An event recovery no session awaits any more ends with nobody to tell, and is told once: a
// session opened later may hold a settlement for it, and only the end cancels that.
func TestMachineFinished_RecoveryWithNoAwaitedSessionIsToldToNoSession(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.close(1)
	es := finishesOf(f, id)
	if len(es) != 1 {
		t.Fatalf("ends = %+v, want exactly one", es)
	}
	if len(es[0].Sessions) != 0 || len(es[0].Dropped) != 0 || !es[0].Event || es[0].Completed {
		t.Fatalf("end = %+v, want an event recovery that failed, told to no session", es[0])
	}
}
