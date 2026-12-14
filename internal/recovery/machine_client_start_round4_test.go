package recovery

import (
	"testing"
	"time"
)

// Round 4: every site that could put the cold start's zero back, or keep it, while a client's start
// stands. Each test fails without the change that the comment names.

// coldTwoSessions has the cold start's full snapshot of pre in flight (accepted) for two
// sessions, session 2 late over it.
func coldTwoSessions(t *testing.T) (*feed, snapshotRequest) {
	t.Helper()
	f := newFeedWith(t, defaultSettings(), statefulWindow)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	p := f.lastSnapshot(pre)
	if !p.after.IsZero() {
		t.Fatalf("setup: the first request is a start %s", fmtTime(p.after))
	}
	f.live(2, pre, 40*time.Second)
	l := f.m.session(sid(2)).lane(pre)
	if !l.lateSet || !l.genuine {
		t.Fatalf("setup: session 2 is not genuinely late")
	}
	return f, p
}

// A lane late over the cold start's full snapshot catches up while that snapshot is in flight, with
// the client's start set before or after: the gap it opens takes the start of the snapshot in
// flight (lateAgain), and no zero, so whatever ends the snapshot, the next request is a start and
// the resume point a time (i2).
func TestClientStart_LateLaneCatchingUpOverTheColdFullKeepsNoZero(t *testing.T) {
	for _, order := range []string{"start then catch up", "catch up then start"} {
		for _, end := range []string{"refused", "lost", "complete"} {
			t.Run(order+"/"+end, func(t *testing.T) {
				f, p := coldTwoSessions(t)
				start := f.now().Add(-time.Minute)
				if order == "start then catch up" {
					f.m.rewind(pre, start, f.stamp())
				}
				catchUp(t, f, p)
				l := f.m.session(sid(2)).lane(pre)
				if order == "catch up then start" {
					f.m.rewind(pre, start, f.stamp())
				}
				if l.gap.asked.fullSnapshot() {
					t.Fatalf("the gap of the lane that caught up asks the zero: %v", l.gap.asked)
				}
				before := len(f.snapshots(pre))
				switch end {
				case "refused":
					f.refuse(p)
				case "lost":
					f.lost(1)
					f.reopened(1)
					f.alive(pre)
				case "complete":
					f.complete(p, 1, 2)
				}
				n := askedAfterCount(t, f, pre, before)
				if end == "complete" {
					// a completed recovery has nothing to ask again but the lane's own late spell
					checkResume(t, f, pre, "complete")
					return
				}
				if n.after.IsZero() || n.after.After(start) {
					t.Errorf("the request after is %s, want a start no later than the client's %s", fmtTime(n.after), fmtTime(start))
				}
				for _, r := range f.snapshots(pre)[before:] {
					if r.after.IsZero() {
						t.Errorf("a full snapshot request after the client's start")
					}
				}
				checkResume(t, f, pre, end)
			})
		}
	}
}

// The queue of a session is lost before it took anything, and the client sets its start before or
// after: the loss boundary of the lane was only the zero seed, so the gap and the checkpoint are
// the start, the resume point a time, and the request a start (i3).
func TestClientStart_LossBeforeTheFirstTakeIsOnlyTheZeroSeed(t *testing.T) {
	for _, order := range []string{"loss then start", "start then loss"} {
		for _, how := range []string{"queue", "connection"} {
			t.Run(order+"/"+how, func(t *testing.T) {
				f := newFeed(t)
				f.open(1, all)
				f.startFeed()
				f.alive(live)
				p := f.lastSnapshot(live)
				if !p.after.IsZero() {
					t.Fatalf("setup: the first request is a start")
				}
				f.accept(p)
				start := f.now().Add(-time.Second)
				var before int
				lose := func() {
					if how == "queue" {
						f.lost(1)
						f.reopened(1)
					} else {
						f.connectionDown()
						f.m.connectionUp()
					}
				}
				if order == "loss then start" {
					lose()
					before = len(f.snapshots(live))
					f.m.rewind(live, start, f.stamp())
				} else {
					before = len(f.snapshots(live))
					f.m.rewind(live, start, f.stamp())
					lose()
				}
				l := f.m.session(sid(1)).lane(live)
				if l.gap == nil || l.gap.from.IsZero() || l.checkpoint.IsZero() {
					t.Fatalf("the lane's gap %+v and checkpoint %s are the zero seed still", l.gap, fmtTime(l.checkpoint))
				}
				if got, ok := f.resume(live); !ok || got.IsZero() {
					t.Errorf("the resume point is %s (%v), want a time", fmtTime(got), ok)
				}
				// a full retry sent before the start may finish: it is refused
				if tr := f.m.byID[live]; tr.active != nil && len(f.snapshots(live)) == before {
					f.refuse(f.lastSnapshot(live))
				}
				n := askedAfterCount(t, f, live, before)
				if n.after.IsZero() || n.after.After(start) {
					t.Errorf("the request after is %s, want a start no later than the client's %s", fmtTime(n.after), fmtTime(start))
				}
				checkResume(t, f, live, order)
			})
		}
	}
}

// The cold start's full snapshot ended (its retry info is remembered) before or after the client's
// start; a timed retry then completes for one session, and the other, which dropped the old
// snapshot, asks for it again: from the start, not from the zero the old record held, now that the
// producer has recovered (i6).
func TestClientStart_EndedColdFullDoesNotReviveTheZeroOnceTheProducerHasRecovered(t *testing.T) {
	for _, order := range []string{"end then start", "start then end"} {
		t.Run(order, func(t *testing.T) {
			f := newFeedWith(t, defaultSettings(), statefulWindow)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.advance(10 * time.Second)
			f.alive(pre)
			f.alive(live)
			p := f.lastSnapshot(pre)
			if !p.after.IsZero() {
				t.Fatalf("setup: the first request is a start")
			}
			f.accept(p)
			f.advance(time.Second)
			f.live(1, pre, 0)
			start := f.now().Add(-time.Second)
			end := func() { f.connectionDown(); f.m.connectionUp() }
			if order == "end then start" {
				end()
				f.m.rewind(pre, start, f.stamp())
			} else {
				f.m.rewind(pre, start, f.stamp())
				end()
			}
			tr := f.m.byID[pre]
			var old *ended
			for i := range tr.ended {
				if tr.ended[i].requestID == p.requestID {
					old = &tr.ended[i]
				}
			}
			if old == nil || !old.undelivered[sid(2)] {
				t.Fatalf("setup: the ended full snapshot does not remember session 2 (%+v)", tr.ended)
			}
			if old.retry.after.IsZero() {
				t.Errorf("the ended full snapshot still asks the zero again")
			}
			// the timed retry completes for session 1 alone: the producer has recovered
			q := askedAfter(t, f, pre, p)
			if q.after.IsZero() {
				// a full retry sent before the start may finish: it is refused
				f.refuse(q)
				q = askedAfter(t, f, pre, q)
			}
			if q.after.IsZero() {
				t.Fatalf("setup: the retry after the start is a full snapshot")
			}
			f.accept(q)
			f.m.recoveryDiscarded(sid(2), pre, q.requestID)
			f.complete(q, 1)
			if !tr.everRecovered {
				t.Fatalf("setup: the producer has not recovered")
			}
			// session 2 drops the old full snapshot after the end
			f.m.recoveryDiscarded(sid(2), pre, p.requestID)
			if g := f.m.session(sid(2)).lane(pre).gap; g == nil || g.asked.fullSnapshot() || g.from.IsZero() {
				t.Errorf("the gap of the session that dropped the old snapshot is %+v: the zero is back", g)
			}
			checkResume(t, f, pre, order)
		})
	}
}

// The safety net's window decision counts the full snapshot the producer's rewind already
// requires (a zero a timeout or give-up left, its session closed): a fresh session with a backlog
// past the window is reset, not marked lagging, since the recovery asked is a full snapshot (i5).
func TestClientStart_NetCountsAFullSnapshotTheRewindRequires(t *testing.T) {
	for _, zero := range []bool{true, false} {
		f := newFeedWith(t, defaultSettings(), 60)
		f.open(1, all)
		f.startFeed()
		f.alive(pre)
		f.alive(live)
		f.complete(f.lastSnapshot(pre), 1)
		f.complete(f.lastSnapshot(live), 1)
		n := &netFeed{feed: f}
		n.runFor(70 * time.Minute)
		f.open(2, all)
		tr := f.m.byID[pre]
		g := &gap{from: f.now().Add(-time.Hour), seq: 1 << 40}
		if zero {
			g.asked = starts(nil).with(time.Time{})
		}
		tr.rewind = g
		g2 := *g
		f.m.byID[live].rewind = &g2
		for _, id := range []int{pre, live} {
			f.m.session(sid(2)).lane(id).checkpoint = f.now().Add(-3 * time.Hour)
		}
		before := n.calls()
		n.stale(2, 70*time.Minute, 5*time.Minute, func() bool { return f.lagging(2) || n.calls() > before })
		if !zero {
			if !f.lagging(2) {
				t.Fatalf("control: a session with a timed rewind should lag (calls %d -> %d)", before, n.calls())
			}
			continue
		}
		if f.lagging(2) {
			t.Fatalf("session 2 is marked lagging although the rewind requires a full snapshot")
		}
	}
}

// The helper every site that joins starts to a gap's or a lane's asked starts goes through: with the
// client's start standing on a producer that has not recovered it takes no zero; on one that has, it
// does.
func TestClientStart_AskedWithAllTakesNoZeroWhileTheStartReplacesTheColdStart(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	tr := f.m.byID[live]
	later := f.now().Add(time.Minute)
	more := starts(nil).with(time.Time{}).with(later)
	if got := f.m.askedWithAll(tr, nil, more); !got.fullSnapshot() || len(got) != 2 {
		t.Fatalf("no client start: %v, want the zero and %s", got, fmtTime(later))
	}
	f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
	if got := f.m.askedWithAll(tr, nil, more); got.fullSnapshot() || len(got) != 1 {
		t.Errorf("the client's start stands: %v, want %s alone", got, fmtTime(later))
	}
	tr.everRecovered = true
	if got := f.m.askedWithAll(tr, nil, more); !got.fullSnapshot() {
		t.Errorf("the producer has recovered: %v, want the zero kept", got)
	}
}
