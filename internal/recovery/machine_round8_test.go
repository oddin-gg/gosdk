package recovery

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// Session 1 takes the marker and closes before it settles through it, then session 2, the
// last one awaited, is taken out of the recovery for a drop. Nothing witnesses that the
// replay arrived: the recovery is not completed, as it is not when the closes come in the
// other order.
func TestRound8_TheDropOfTheLastSessionAfterAnUnsettledCloseDoesNotComplete(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotCompleteReceived(1, pre, r.requestID) // received, not settled
	f.close(1)
	f.cat.disabled[pre] = true
	f.m.recoveryDiscarded(sid(2), pre, r.requestID)
	for _, e := range finishesOf(f, r.requestID) {
		if e.Completed {
			t.Fatalf("completed although the only session that took the marker closed unsettled: %+v", e)
		}
	}
	if f.m.byID[pre].active != nil && f.m.byID[pre].active.requestID == r.requestID {
		t.Fatal("the recovery is still in flight")
	}
}

// The same with the order of the two reversed (the rule that stands) and with the first
// session settling before it closes (it delivered: the recovery completes).
func TestRound8_AnUnsettledCloseAndADropGiveTheSameEndInEitherOrder(t *testing.T) {
	for _, settle := range []bool{false, true} {
		for _, dropFirst := range []bool{false, true} {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.alive(pre)
			r := f.lastSnapshot(pre)
			f.accept(r)
			f.snapshotCompleteReceived(1, pre, r.requestID)
			if settle {
				f.markerSettled(1, pre, r.requestID)
			}
			drop := func() {
				f.cat.disabled[pre] = true
				f.m.recoveryDiscarded(sid(2), pre, r.requestID)
			}
			if dropFirst {
				drop()
				f.close(1)
			} else {
				f.close(1)
				drop()
			}
			es := finishesOf(f, r.requestID)
			if len(es) != 1 || es[0].Completed != settle {
				t.Fatalf("settle=%v dropFirst=%v: ends = %+v, want one, completed=%v", settle, dropFirst, es, settle)
			}
		}
	}
}

// A request leaves the actor's in-flight registry before the end is told: a receipt that
// arrives in between must not register a settlement nobody cancels.
func TestRound8_AnEventRecoveryLeavesFlightBeforeItsEndIsTold(t *testing.T) {
	ends := map[string]func(f *feed, id int){
		"completed": func(f *feed, id int) { f.snapshotComplete(1, pre, id) },
		"refused":   func(f *feed, id int) { f.refuseEvent(id) },
		"lost":      func(f *feed, id int) { f.lost(1) },
		"expired": func(f *feed, id int) {
			f.runWithAlives(361 * time.Minute)
		},
	}
	for name, end := range ends {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		first := f.lastSnapshot(pre)
		f.accept(first)
		f.snapshotComplete(1, pre, first.requestID)
		id := f.recoverEvent(pre)
		if name != "refused" {
			f.acceptEvent(id)
		}
		f.out.order = nil
		end(f, id)
		want := strconv.Itoa(id)
		left := slices.Index(f.out.order, "ended:"+want)
		told := slices.Index(f.out.order, "finished:"+want)
		if left < 0 || told < 0 || left > told {
			t.Fatalf("%s: order = %v, want ended:%s before finished:%s", name, f.out.order, want, want)
		}
	}
}

// All receipts arrived, and the recovery runs out of time only because the sessions have
// not settled: the cause told is the missing settlement, not a missing snapshot_complete.
func TestRound8_ATimeoutWithEveryReceiptInNamesTheMissingSettlement(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	r := f.lastSnapshot(pre)
	f.accept(r)
	f.snapshotCompleteReceived(1, pre, r.requestID)
	f.logs.take()
	f.runWithAlives(361 * time.Minute)
	var failed string
	for _, l := range f.logs.take() {
		if strings.Contains(l, "Recovery "+strconv.Itoa(r.requestID)) && strings.Contains(l, "failed") {
			failed = l
		}
	}
	if failed == "" {
		t.Fatal("the timeout was not logged")
	}
	if strings.Contains(failed, "no snapshot complete") || !strings.Contains(failed, "settle") {
		t.Fatalf("logged %q, want the missing settlement as the cause", failed)
	}

	// and for an event recovery: the cause reaches the outcome's error
	g := newFeed(t)
	g.open(1, all)
	g.startFeed()
	g.alive(pre)
	first := g.lastSnapshot(pre)
	g.accept(first)
	g.snapshotComplete(1, pre, first.requestID)
	id := g.recoverEvent(pre)
	g.acceptEvent(id)
	g.snapshotCompleteReceived(1, pre, id)
	g.runWithAlives(361 * time.Minute)
	end := g.expectEnded(id, types.RecoveryStatusTimedOut)
	if end.err == nil || strings.Contains(end.err.Error(), "no snapshot complete") || !strings.Contains(end.err.Error(), "settle") {
		t.Fatalf("event recovery ended with %v, want the missing settlement as the cause", end.err)
	}
}
