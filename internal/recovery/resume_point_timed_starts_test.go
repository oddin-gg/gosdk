package recovery

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// Renumbering a covered gap takes the zero off gap.asked and keeps every timed start next to it
// (withoutFullSnapshot, not a clear): a recovery that asks again after a refusal needs the zero
// and the timed start (inside the edge margin) both, a completion leaves the timed start.
func TestRenumberingKeepsTheTimedStartsAlongsideTheZero(t *testing.T) {
	setup := func(t *testing.T, accepted bool) (*feed, snapshotRequest, *gap, time.Time) {
		f := newFeed(t)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		req := f.lastSnapshot(pre)
		if accepted {
			f.accept(req)
		}
		g := f.m.session(sid(1)).lane(pre).gap
		tr := f.m.byID[pre]
		if g == nil || tr.active == nil || !tr.active.after.IsZero() || g.seq > tr.active.covers {
			t.Fatalf("setup: gap %+v active %+v", g, tr.active)
		}
		at := f.now().Add(-10 * time.Minute)
		g.asked = g.asked.with(time.Time{}).with(at)
		if !g.asked.fullSnapshot() || !slices.Contains(g.asked, at) {
			t.Fatalf("setup: asked %v", g.asked)
		}
		f.m.renumbering(tr, g)
		// a joined start makes it a new gap the recovery does not cover (uncover)
		f.m.gapSeq++
		g.seq = f.m.gapSeq
		if g.renumberedFrom != tr.active || g.asked.fullSnapshot() || !slices.Equal(g.asked, starts{at}) {
			t.Fatalf("renumbered: renumberedFrom %v asked %v, want the timed start %s alone", g.renumberedFrom != nil, g.asked, fmtTime(at))
		}
		if !f.m.owesFullSnapshot(tr) {
			t.Fatal("renumbered: the zero is not owed while the covering full snapshot is in flight")
		}
		return f, req, g, at
	}
	t.Run("refused: the zero comes back next to the timed start", func(t *testing.T) {
		f, req, g, at := setup(t, false)
		f.m.answered(req.requestID, errors.New("503"))
		if g.renumberedFrom != nil || !g.asked.fullSnapshot() || !slices.Contains(g.asked, at) {
			t.Fatalf("after the refusal: renumberedFrom %v asked %v, want the zero and %s", g.renumberedFrom != nil, g.asked, fmtTime(at))
		}
	})
	t.Run("completed: the timed start stays, the zero is closed", func(t *testing.T) {
		f, req, g, at := setup(t, true)
		f.snapshotComplete(1, pre, req.requestID)
		if f.m.session(sid(1)).lane(pre).gap != g || (g.renumberedFrom != nil || g.asked.fullSnapshot() || !slices.Contains(g.asked, at)) {
			t.Fatalf("after the completion: renumberedFrom %v asked %v, want %s without the zero", g.renumberedFrom != nil, g.asked, fmtTime(at))
		}
		if f.m.owesFullSnapshot(f.m.byID[pre]) {
			t.Fatal("after the completion the full snapshot is still owed")
		}
	})
}

// The client's start X is set after the first full snapshot was refused, a new subscription opens
// during the backoff, and the original one closes. The request after that starts no later than X
// (a full snapshot is no later either: the zero may be inherited from the producer's earlier
// request, see "Not covered"), and the published point never passes X.
func TestNewSubscriptionDuringBackoffStartsFromTheClientStart(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	req := f.lastSnapshot(pre)
	f.refuse(req)
	x := f.now().Add(-20 * time.Minute)
	f.m.rewind(pre, x, f.stamp())
	f.open(2, all)
	ln := f.m.session(sid(2)).lane(pre)
	if ln.gap == nil || (!ln.gap.from.IsZero() && ln.gap.from.After(x)) {
		t.Fatalf("the new lane's gap %+v, want a start no later than the client start %s", ln.gap, fmtTime(x))
	}
	if !ln.checkpoint.IsZero() && ln.checkpoint.After(x) {
		t.Fatalf("the new lane's checkpoint %s, want no later than %s", fmtTime(ln.checkpoint), fmtTime(x))
	}
	checkResume(t, f, pre, "the original session still open")
	f.close(1)
	if f.m.session(sid(1)) != nil {
		t.Fatal("setup: session 1 is open")
	}
	next := askedAfter(t, f, pre, req)
	if !next.after.IsZero() && next.after.After(x) {
		t.Fatalf("the request after session 1 closed asks %s, want a full snapshot or a start no later than the client start %s", fmtTime(next.after), fmtTime(x))
	}
	checkResume(t, f, pre, "the remaining subscription")
	if got, ok := f.resume(pre); ok && !got.IsZero() && got.After(x) {
		t.Fatalf("the point after session 1 closed is %s, want no later than %s", fmtTime(got), fmtTime(x))
	}
}
