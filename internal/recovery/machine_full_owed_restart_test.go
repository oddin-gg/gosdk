package recovery

import (
	"testing"
	"time"
)

// A full snapshot that is owed for a producer (asked again, or missed by a session that opened
// while one was in flight) is part of the resume point: while it is owed the point is the zero
// time, and a client that closes cleanly and restarts from it asks for a full snapshot, never a
// timed recovery that would skip the state older than the time.

// restartFirstRequest starts a new machine from the persisted point the way a client does, the
// producer's start set before the feed opens, and returns its first request of the producer.
func restartFirstRequest(t *testing.T, point time.Time) snapshotRequest {
	t.Helper()
	restart := newFeed(t)
	restart.clock.advance(5 * time.Minute)
	restart.cat.from[pre] = point
	restart.open(1, all)
	restart.startFeed()
	restart.alive(pre)
	return restart.lastSnapshot(pre)
}

// session 2 opened during the second full snapshot and loses its queue: its gap starts at a time
// but needs a full snapshot (missedFull). The point persisted at a clean close while the retry is
// not complete is the zero time, and a restart from it asks a full snapshot; once the retry
// completes for everyone the point is a time again.
func TestFullOwedRestart_SessionOpenedMidFlightLosesItsQueue(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.lost(2)
	f.reopened(2)
	f.complete(p, 1)
	f.complete(l, 1)
	r := askedAfter(t, f, pre, p)
	if !r.after.IsZero() {
		t.Fatalf("setup: the retry is a start %s, want a full snapshot", fmtTime(r.after))
	}
	if g := f.m.session(sid(2)).lane(pre).gap; g == nil || g.from.IsZero() {
		t.Fatalf("setup: the lane's gap %+v does not start at a time", g)
	}
	if got, ok := f.resume(pre); !ok || !got.IsZero() {
		t.Fatalf("the point while the full snapshot is owed is %s (%v), want the zero time", fmtTime(got), ok)
	}
	// a clean close before the retry completes
	f.m.beginClosing()
	f.m.publishResumePoints()
	f.close(1)
	f.close(2)
	point, ok := f.resume(pre)
	if !ok || !point.IsZero() {
		t.Fatalf("the point at the clean close is %s (%v), want the zero time", fmtTime(point), ok)
	}
	if first := restartFirstRequest(t, point); !first.after.IsZero() {
		t.Errorf("the restart's first request is a start %s, want a full snapshot", fmtTime(first.after))
	}
}

// the same state, but the retry completes: the point is a time again, so the owed point does not
// stay once nothing is owed.
func TestFullOwedRestart_PointIsATimeOnceTheRetryCompletes(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.lost(2)
	f.reopened(2)
	f.complete(p, 1)
	f.complete(l, 1)
	r := askedAfter(t, f, pre, p)
	f.complete(r, 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	if got, ok := f.resume(pre); !ok || got.IsZero() {
		t.Errorf("the point after the retry completed is %s (%v), want a time", fmtTime(got), ok)
	}
	checkResume(t, f, pre, "after the retry completed")
}
