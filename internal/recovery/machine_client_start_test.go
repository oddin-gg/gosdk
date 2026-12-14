package recovery

import (
	"errors"
	"testing"
	"time"
)

// A start the client sets on a producer that has not recovered replaces the full snapshot of
// its cold start: the client has everything up to its start. So, in every order of the start
// and of the end of the full snapshot in flight (refused, timed out, given up, lost with a
// queue or the connection, discarded), the next request is a start, the client's, and the
// resume point is that start, never the zero time.

// coldFullEnd ends the cold start's full snapshot p, in flight and accepted unless it is refused.
type coldFullEnd struct {
	name   string
	accept bool
	do     func(f *feed, p snapshotRequest)
}

var coldFullEnds = []coldFullEnd{
	{"refused", false, func(f *feed, p snapshotRequest) { f.m.answered(p.requestID, errors.New("503")) }},
	{"timed out", true, func(f *feed, p snapshotRequest) {
		for i := 0; i < 40 && f.m.byID[live].active != nil; i++ {
			f.runWithAlives(30 * time.Second)
		}
	}},
	{"queue lost", true, func(f *feed, p snapshotRequest) { f.lost(1); f.reopened(1) }},
	{"connection lost", true, func(f *feed, p snapshotRequest) { f.connectionDown(); f.m.connectionUp() }},
	{"discarded", true, func(f *feed, p snapshotRequest) { f.m.recoveryDiscarded(sid(1), live, p.requestID) }},
	{"given up", true, func(f *feed, p snapshotRequest) { f.clock.advance(time.Second); f.unsubscribed(live) }},
}

func TestClientStart_ReplacesTheColdStartsFullSnapshotInEveryOrder(t *testing.T) {
	for _, order := range []string{"start then end", "end then start"} {
		for _, e := range coldFullEnds {
			for _, gapOfTheProducer := range []bool{false, true} {
				if gapOfTheProducer && (e.name == "timed out" || e.name == "given up") {
					// the snapshot is not accepted while the producer's gap is renumbered: it
					// cannot time out or be given up
					continue
				}
				name := order + "/" + e.name
				if gapOfTheProducer {
					name += "/producer's gap"
				}
				t.Run(name, func(t *testing.T) {
					f := newFeed(t)
					f.open(1, all)
					f.startFeed()
					if gapOfTheProducer {
						// the producer says unsubscribed: its own gap opens with the request
						f.unsubscribed(live)
					} else {
						f.alive(live)
					}
					p := f.lastSnapshot(live)
					if !p.after.IsZero() {
						t.Fatalf("setup: the first request is a start %s", fmtTime(p.after))
					}
					if e.accept && !gapOfTheProducer {
						f.accept(p)
					}
					if gapOfTheProducer {
						// and says it again: its own gap, which the full snapshot covers, is
						// renumbered (its zero deferred)
						f.clock.advance(time.Second)
						f.unsubscribed(live)
						if tr := f.m.byID[live]; tr.gap == nil || tr.gap.renumberedFrom == nil {
							t.Fatalf("setup: the producer's gap is not renumbered: %+v", tr.gap)
						}
					}
					f.clock.advance(time.Second)
					f.live(1, live, 0)
					start := f.now().Add(-time.Second)
					// the requests out before the client's start (the cold start's, and a retry a
					// lost queue, a lost connection or a discard sent at once) were full snapshots
					// the start came after; one still in flight may finish, so it is refused
					var before int
					if order == "start then end" {
						before = len(f.snapshots(live))
						f.m.rewind(live, start, f.stamp())
						e.do(f, p)
					} else {
						e.do(f, p)
						before = len(f.snapshots(live))
						f.m.rewind(live, start, f.stamp())
					}
					if tr := f.m.byID[live]; tr.active != nil && len(f.snapshots(live)) == before {
						f.m.answered(tr.active.requestID, errors.New("503"))
					}
					for i := range before {
						if !f.snapshots(live)[i].after.IsZero() {
							t.Errorf("setup: request %d before the start is a start", i)
						}
					}
					// the resume point is the client's start, whatever the end
					if got, ok := f.resume(live); !ok || got.IsZero() || got.After(start) || (!gapOfTheProducer && !got.Equal(start)) {
						t.Errorf("the resume point is %s (%v), want the client's start %s", fmtTime(got), ok, fmtTime(start))
					}
					checkResume(t, f, live, "after the end")
					n := askedAfterCount(t, f, live, before)
					if n.after.IsZero() || n.after.After(start) || (!gapOfTheProducer && !n.after.Equal(start)) {
						t.Errorf("the request after is %s, want the client's start %s", fmtTime(n.after), fmtTime(start))
					}
					// every request after the start's, however many, is a start: no full snapshot
					full := 0
					for _, r := range f.snapshots(live)[before:] {
						if r.after.IsZero() {
							full++
						}
					}
					if full != 0 {
						t.Errorf("%d full snapshot request(s) after the client's start, want none", full)
					}
					if got, ok := f.resume(live); !ok || got.IsZero() || got.After(start) {
						t.Errorf("the resume point with the request out is %s (%v), want the client's start %s", fmtTime(got), ok, fmtTime(start))
					}
				})
			}
		}
	}
}

// askedAfterCount runs on until more than n requests of the producer are out, and returns the
// n+1st.
func askedAfterCount(t *testing.T, f *feed, p, n int) snapshotRequest {
	t.Helper()
	for range 400 {
		if all := f.snapshots(p); len(all) > n {
			return all[n]
		}
		f.runWithAlives(5 * time.Second)
	}
	t.Fatalf("no request after the first %d", n)
	return snapshotRequest{}
}

// A session that must get a full snapshot again on a producer that has recovered keeps it,
// whatever the client's rewind: only a producer that has not recovered has its cold start's
// full snapshot replaced by a start.
func TestClientStart_RewindKeepsTheFullSnapshotASessionIsOwed(t *testing.T) {
	t.Run("session opened while the full snapshot was in flight, then lost its queue", func(t *testing.T) {
		f, p, l := secondFullInFlight(t)
		f.lost(2)
		f.reopened(2)
		f.m.rewind(pre, f.now().Add(-time.Hour), f.stamp())
		f.complete(p, 1)
		f.complete(l, 1)
		if n := askedAfter(t, f, pre, p); !n.after.IsZero() {
			t.Errorf("a rewind dropped the full snapshot session 2 is owed: the request is a start %s", fmtTime(n.after))
		}
		checkResume(t, f, pre, "rewind")
	})
	t.Run("full snapshot of a recovered producer given up", func(t *testing.T) {
		f, p, _ := secondFullInFlight(t)
		f.accept(p)
		f.lost(1)
		f.reopened(1)
		f.m.rewind(pre, f.now().Add(-time.Hour), f.stamp())
		f.alive(pre)
		if n := askedAfter(t, f, pre, p); !n.after.IsZero() {
			t.Errorf("a rewind dropped the full snapshot a lost queue asks again: the request is a start %s", fmtTime(n.after))
		}
		checkResume(t, f, pre, "rewind")
	})
}

// the first full snapshot is in flight, a second session opens while it is (it does not wait for
// it, so it missed it), and the client sets its start, in either order with the session's open:
// the start replaces what the session missed of the cold start's snapshot
func TestClientStart_ReplacesWhatASessionMissedOfTheColdStart(t *testing.T) {
	for _, order := range []string{"start then open", "open then start"} {
		t.Run(order, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.startFeed()
			f.alive(live)
			p := f.lastSnapshot(live)
			f.clock.advance(time.Second)
			f.live(1, live, 0)
			start := f.now().Add(-time.Second)
			if order == "start then open" {
				f.m.rewind(live, start, f.stamp())
				f.open(2, all)
			} else {
				f.open(2, all)
				if !f.m.session(sid(2)).lane(live).missedFull {
					t.Fatalf("setup: the session that opened mid-flight did not miss the snapshot")
				}
				f.m.rewind(live, start, f.stamp())
			}
			if f.m.session(sid(2)).lane(live).missedFull {
				t.Errorf("the lane still asks the full snapshot the client's start replaced")
			}
			f.complete(p, 1)
			if n := askedAfter(t, f, live, p); n.after.IsZero() {
				t.Errorf("the request after asks a full snapshot, want the client's start")
			}
			checkResume(t, f, live, order)
		})
	}
}

// the client's start replaces the cold start's full snapshot only until a recovery completes for
// a session: once it has, what a session is owed is its own, and a start the client set before
// does not drop it
func TestClientStart_DoesNotReplaceWhatASessionIsOwedOnceTheProducerHasRecovered(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	p := f.lastSnapshot(live)
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
	f.accept(p)
	f.complete(p, 1)
	if !f.m.byID[live].everRecovered {
		t.Fatalf("setup: the producer has not recovered")
	}
	// the queue is lost before the session takes anything after the complete: what it held may
	// have been the snapshot's replay, and only a full snapshot gives that again
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	n := askedAfter(t, f, live, p)
	if !n.after.IsZero() {
		t.Errorf("a lost queue after a completed full snapshot asked a start %s, want the full snapshot", fmtTime(n.after))
	}
}

// and a session that opens while the second full snapshot is in flight, after the producer has
// recovered, misses it: it is owed a full snapshot, whatever start the client set at the cold start
func TestClientStart_SessionOpenedDuringAFullSnapshotOfARecoveredProducerIsOwedIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	p := f.lastSnapshot(live)
	f.clock.advance(time.Second)
	f.live(1, live, 0)
	f.m.rewind(live, f.now().Add(-time.Second), f.stamp())
	f.accept(p)
	f.complete(p, 1)
	f.lost(1)
	f.reopened(1)
	f.alive(live)
	n := askedAfter(t, f, live, p)
	if !n.after.IsZero() {
		t.Fatalf("setup: the request after a lost queue is a start %s", fmtTime(n.after))
	}
	f.open(2, all)
	if !f.m.session(sid(2)).lane(live).missedFull {
		t.Fatalf("setup: session 2 did not miss the full snapshot in flight")
	}
	f.lost(2)
	f.reopened(2)
	f.complete(n, 1)
	if next := askedAfter(t, f, live, n); !next.after.IsZero() {
		t.Errorf("session 2 is owed a full snapshot, the request is a start %s", fmtTime(next.after))
	}
}

// a session late on a producer that has not recovered, over the cold start's full snapshot, and
// the client's start, in either order with the end of that snapshot (a refusal) or a disable and
// enable of the producer: the late lane keeps no zero, and a loss of its queue asks the start. Without
// the start (the control) the late lane keeps the zero.
func TestClientStart_LateLaneOfTheColdStartKeepsNoZero(t *testing.T) {
	for _, order := range []string{"no start", "start then end", "end then start", "start then disable and enable"} {
		t.Run(order, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.advance(10 * time.Second)
			f.alive(live)
			p := f.lastSnapshot(live)
			if !p.after.IsZero() {
				t.Fatalf("setup: the first request is a start")
			}
			f.live(2, live, 40*time.Second)
			l := f.m.session(sid(2)).lane(live)
			if !l.lateSet {
				t.Fatalf("setup: session 2 is not late")
			}
			start := f.now().Add(-time.Minute)
			switch order {
			case "no start":
				f.refuse(p)
			case "start then end":
				f.m.rewind(live, start, f.stamp())
				f.refuse(p)
			case "end then start":
				f.refuse(p)
				f.m.rewind(live, start, f.stamp())
			case "start then disable and enable":
				f.m.rewind(live, start, f.stamp())
				f.advance(time.Second)
				f.cat.setDisabled(live, true)
				f.advance(time.Second)
				f.cat.setDisabled(live, false)
				f.advance(time.Second)
				f.refuse(p)
			}
			if order == "no start" {
				if !l.lateAsked.fullSnapshot() {
					t.Fatalf("control: the late lane does not keep the zero: %v", l.lateAsked)
				}
				return
			}
			if l.lateAsked.fullSnapshot() || (l.gap != nil && l.gap.asked.fullSnapshot()) {
				t.Errorf("the late lane keeps the zero: %v, gap %+v", l.lateAsked, l.gap)
			}
			f.lost(2)
			f.reopened(2)
			if n := askedAfter(t, f, live, p); n.after.IsZero() {
				t.Errorf("the request after asks a full snapshot, want the client's start")
			}
			checkResume(t, f, live, order)
		})
	}
}
