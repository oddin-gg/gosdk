package recovery

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Breaker cases for the end-of-recovery report (RequestEnd) the client turns into markers.

func finishesOf(f *feed, req int) []RequestEnd {
	var out []RequestEnd
	for _, e := range f.out.finishes {
		if e.RequestID == req {
			out = append(out, e)
		}
	}
	return out
}

// The only session closes after the API accepted the snapshot recovery but before it took the
// snapshot_complete. The rule is old and stays (see sessionClosed, and
// TestMachineHold_SessionThatClosesIsNotKeptInTheHold): with no session left to wait for, nothing
// would ever complete it, so it completes and the producer is up. Nothing is lost by it: no
// session is left to be told (no marker is owed, Sessions is empty), the recovery witnessed by
// none leaves the producer as never recovered, and a session opened afterwards is seeded like
// the first one and asks for its own recovery.
func TestBreaker_LastSessionClosingAfterTheApiAcceptedCompletesWithNobodyToTell(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.close(1)
	es := finishesOf(f, r.requestID)
	if len(es) != 1 {
		t.Fatalf("the recovery ended %d times, want exactly once: %+v", len(es), es)
	}
	if len(es[0].Sessions) != 0 || len(es[0].Dropped) != 0 {
		t.Errorf("an end told to sessions although none was left: %+v", es[0])
	}
	if f.isDown(pre) {
		t.Fatal("the documented rule: nothing is awaited, the producer is up")
	}
	asked := len(f.snapshots(pre))
	f.open(2, all)
	f.alive(pre)
	if got := len(f.snapshots(pre)); got <= asked || !f.isDown(pre) {
		t.Fatalf("a session opened after it must ask for its own recovery (snapshots %d -> %d, down=%v)", asked, got, f.isDown(pre))
	}
}

// A session taken out of a recovery because the producer was disabled while its replay arrived
// awaited the recovery: it must be told how it ended (it got replay messages and, with the
// markers on, waits for the end).
func TestBreaker_SessionTakenOutOfARecoveryIsStillToldItEnded(t *testing.T) {
	f2 := newFeed(t)
	f2.open(1, all)
	f2.open(2, all)
	f2.startFeed()
	f2.alive(live)
	r2 := f2.lastSnapshot(live)
	f2.accept(r2)
	f2.cat.disabled[live] = true
	f2.m.recoveryDiscarded(sid(2), live, r2.requestID)
	delete(f2.cat.disabled, live)
	f2.snapshotComplete(1, live, r2.requestID)
	es := finishesOf(f2, r2.requestID)
	if len(es) != 1 {
		t.Fatalf("finishes of the request = %d, want 1: %+v", len(es), es)
	}
	told := map[int]bool{}
	for _, id := range es[0].Sessions {
		told[int(id[15])] = true
	}
	if !told[2] {
		t.Fatalf("session 2 awaited recovery %d and was dropped from it, but is not told it ended: %+v", r2.requestID, es[0])
	}
}

// Duplicate and late snapshot_completes, and one for an unknown request, give no second end.
func TestBreaker_DuplicateAndLateSnapshotCompleteEndsOnce(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.snapshotComplete(1, pre, r.requestID) // duplicate while still waiting for 2
	f.snapshotComplete(2, pre, r.requestID)
	f.snapshotComplete(2, pre, r.requestID) // late duplicate
	f.snapshotComplete(1, pre, r.requestID+1000)
	f.snapshotComplete(1, pre, 0)
	f.advance(10 * time.Minute)
	if n := len(finishesOf(f, r.requestID)); n != 1 {
		t.Fatalf("the recovery ended %d times, want once", n)
	}
	for _, e := range f.out.finishes {
		if e.RequestID != r.requestID {
			t.Fatalf("an end for a request that was never asked for: %+v", e)
		}
	}
}

// After one session took its snapshot_complete, the recovery fails by deadline: every session
// that awaited it, the one that took it included, is told failed, once; the producer stays
// down.
func TestBreaker_DeadlineAfterOneSessionTookItEndsFailedOnceForBoth(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.advance(f.m.settings.snapshotCompleteTimeout + 2*time.Second)
	es := finishesOf(f, r.requestID)
	if len(es) != 1 || es[0].Completed || len(es[0].Sessions) != 2 {
		t.Fatalf("ends = %+v, want one failed end for both sessions", es)
	}
	if !f.isDown(pre) {
		t.Fatal("producer up after the recovery failed")
	}
	f.snapshotComplete(2, pre, r.requestID) // late
	if n := len(finishesOf(f, r.requestID)); n != 1 {
		t.Fatalf("a late snapshot_complete made %d ends", n)
	}
}

// A channel lost on session 2 between the replay and its snapshot_complete, after session 1
// took its own: the recovery must not end as completed.
func TestBreaker_ChannelLostBetweenReplayAndSnapshotCompleteNeverCompletes(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotComplete(1, pre, r.requestID)
	f.lost(2)
	f.reopened(2)
	f.snapshotComplete(2, pre, r.requestID) // the old one arrives on the new channel
	// exactly one end for the request, failed, told to both sessions that awaited it: marker
	// consumers must not be left waiting, and nothing may be told twice
	requireOneFailedEnd := func(stage string) {
		t.Helper()
		es := finishesOf(f, r.requestID)
		if len(es) != 1 {
			t.Fatalf("%s: %d ends for the request, want exactly one failed: %+v", stage, len(es), es)
		}
		e := es[0]
		if e.Completed {
			t.Fatalf("%s: completed although session 2 lost its channel before its snapshot_complete: %+v", stage, e)
		}
		if len(e.Sessions) != 2 || !slices.Contains(e.Sessions, sid(1)) || !slices.Contains(e.Sessions, sid(2)) {
			t.Fatalf("%s: the failed end is told to %v, want sessions 1 and 2", stage, e.Sessions)
		}
	}
	requireOneFailedEnd("after the channel was lost")
	f.snapshotComplete(2, pre, r.requestID) // the late one, on the new channel
	requireOneFailedEnd("after the late snapshot_complete")
}

// Every end, over a failed recovery and the one that replaces it, is told exactly once per request.
func TestBreaker_RefusedThenRetriedEndsOncePerRequest(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.refuse(r)
	f.runWithAlives(2 * time.Minute)
	r2 := f.lastSnapshot(pre)
	if r2.requestID == r.requestID {
		t.Fatalf("no retry of the refused request %d in the window", r.requestID)
	}
	f.complete(r2, 1)
	seen := map[int]int{}
	for _, e := range f.out.finishes {
		seen[e.RequestID]++
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("request %d ended %d times", id, n)
		}
	}
	if es := finishesOf(f, r2.requestID); len(es) != 1 || !es[0].Completed {
		t.Fatalf("second request ends = %+v", es)
	}
}

// A session taken out of an event recovery that completes for the other is told the end as dropped.
func TestBreaker_SessionTakenOutOfAnEventRecoveryIsToldItInDropped(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, id)
	delete(f.cat.disabled, live)
	f.snapshotComplete(1, live, id)
	es := finishesOf(f, id)
	if len(es) != 1 || !es[0].Event || len(es[0].Dropped) != 1 || es[0].Dropped[0] != sid(2) || len(es[0].Sessions) != 2 {
		t.Fatalf("ends = %+v, want one event end with session 2 dropped and both told", es)
	}
}

// A session taken out of a recovery that then departs (closes) is no longer told the end:
// the subscription is gone or going, and a marker queued for it would have no sender. The
// session that is still there is told, and only it.
func TestBreaker_ADepartedDroppedSessionIsNotToldTheEnd(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(live)
	r := f.lastSnapshot(live)
	f.accept(r)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, r.requestID)
	delete(f.cat.disabled, live)
	f.close(2)
	f.snapshotComplete(1, live, r.requestID)
	es := finishesOf(f, r.requestID)
	if len(es) != 1 {
		t.Fatalf("finishes of the request = %d, want 1: %+v", len(es), es)
	}
	for _, id := range es[0].Sessions {
		if id == sid(2) {
			t.Fatalf("the departed session is told the end: %+v", es[0])
		}
	}
	for _, id := range es[0].Dropped {
		if id == sid(2) {
			t.Fatalf("the departed session is listed as dropped: %+v", es[0])
		}
	}
	if len(es[0].Sessions) != 1 || es[0].Sessions[0] != sid(1) {
		t.Fatalf("Sessions = %v, want session 1 only", es[0].Sessions)
	}
}

// The same for an event recovery.
func TestBreaker_ADepartedDroppedSessionIsNotToldTheEndOfAnEventRecovery(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.bothUp(1, 2)
	id := f.recoverEvent(live)
	f.acceptEvent(id)
	f.cat.disabled[live] = true
	f.m.recoveryDiscarded(sid(2), live, id)
	delete(f.cat.disabled, live)
	f.close(2)
	f.snapshotComplete(1, live, id)
	es := finishesOf(f, id)
	if len(es) != 1 {
		t.Fatalf("finishes of the request = %d, want 1: %+v", len(es), es)
	}
	for _, s := range append(append([]uuid.UUID{}, es[0].Sessions...), es[0].Dropped...) {
		if s == sid(2) {
			t.Fatalf("the departed session is told the end: %+v", es[0])
		}
	}
}
