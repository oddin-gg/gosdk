package recovery

import (
	"errors"
	"testing"
	"time"
)

// A start the client sets (rewind) never removes a full snapshot a session is owed: a zero
// asked or owed stays until a full snapshot completes for it, whatever the order of the start
// and of the end of the cold start's full snapshot. The start shapes only a request not asked
// yet (the first one is timed from it) and lowers timed starts. Worst case one more full
// snapshot, never a loss: no request starts later than the oldest point missed.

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
	{"disabled and enabled", false, func(f *feed, p snapshotRequest) {
		f.advance(time.Second)
		f.cat.setDisabled(live, true)
		f.advance(time.Second)
		f.cat.setDisabled(live, false)
		f.advance(time.Second)
		// not accepted: the refusal ends it, and the recovery is not left to time out
		f.refuse(p)
		if a := f.m.byID[live].active; a != nil && a.requestID == p.requestID {
			f.t.Errorf("the refusal did not end the recovery %d", p.requestID)
		}
	}},
}

// everyRequestAfterIsFullUntilOneCompletes drives the producer on: every request out after
// the first n is a full snapshot until one completes, and then nothing more is asked.
func everyRequestAfterIsFullUntilOneCompletes(t *testing.T, f *feed, p, n int, what string) {
	t.Helper()
	next := askedAfterCount(t, f, p, n)
	if !next.after.IsZero() {
		t.Fatalf("%s: the request after is a start %s, a full snapshot is owed", what, fmtTime(next.after))
	}
	checkResume(t, f, p, what)
	f.accept(next)
	f.complete(next, 1)
	checkResume(t, f, p, what+" after the complete")
	f.runWithAlives(time.Minute)
	for _, r := range f.snapshots(p)[n:] {
		if !r.after.IsZero() {
			t.Errorf("%s: a start %s asked after a full snapshot is owed", what, fmtTime(r.after))
		}
	}
	if f.m.byID[p].active != nil {
		t.Errorf("%s: a recovery is still asked after the full snapshot completed", what)
	}
}

func TestClientStart_NeverRemovesTheColdStartsFullSnapshotInAnyOrder(t *testing.T) {
	for _, order := range []string{"start then end", "end then start"} {
		for _, e := range coldFullEnds {
			for _, gapOfTheProducer := range []bool{false, true} {
				if gapOfTheProducer && (e.name == "timed out" || e.name == "given up" || e.name == "disabled and enabled") {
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
						f.clock.advance(time.Second)
						f.unsubscribed(live)
					}
					f.clock.advance(time.Second)
					f.live(1, live, 0)
					start := f.now().Add(-time.Second)
					var before int
					if order == "start then end" {
						f.m.rewind(live, start, f.stamp())
						e.do(f, p)
					} else {
						e.do(f, p)
						f.m.rewind(live, start, f.stamp())
					}
					// the requests out so far are full snapshots (the cold start's, and a retry a
					// lost queue, connection or discard sent at once); the one in flight is refused,
					// and the first request after is the one to look at
					if tr := f.m.byID[live]; tr.active != nil {
						f.m.answered(tr.active.requestID, errors.New("503"))
					}
					before = len(f.snapshots(live))
					for i, r := range f.snapshots(live) {
						if !r.after.IsZero() {
							t.Fatalf("request %d before the end is a start %s", i, fmtTime(r.after))
						}
					}
					if got, ok := f.resume(live); ok && got.After(start) {
						t.Errorf("the resume point %s passes the client's start %s", fmtTime(got), fmtTime(start))
					}
					everyRequestAfterIsFullUntilOneCompletes(t, f, live, before, name)
				})
			}
		}
	}
}

// A start set before the first request shapes it: the first request is timed from the start.
func TestClientStart_BeforeTheFirstRequestShapesIt(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	start := f.now().Add(-time.Hour)
	f.m.rewind(live, start, f.stamp())
	f.alive(live)
	p := f.lastSnapshot(live)
	if p.after.IsZero() || p.after.After(start) {
		t.Fatalf("the first request after the start asks %s, want a start no later than %s", fmtTime(p.after), fmtTime(start))
	}
	checkResume(t, f, live, "start first")
}

// A start never lowers a timed start's lower neighbour away: it only lowers (earlierOf), so a
// loss older than the start stays the request's start.
func TestClientStart_ADisabledPeriodLossOlderThanTheStartStaysTheRequestsStart(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	p := f.lastSnapshot(live)
	f.advance(time.Second)
	f.live(1, live, 0)
	lostAt := f.now()
	f.advance(time.Second)
	f.cat.setDisabled(live, true)
	f.advance(time.Second)
	f.cat.setDisabled(live, false)
	f.advance(time.Second)
	f.alive(live)
	f.advance(time.Second)
	f.m.rewind(live, f.now(), f.stamp())
	f.refuse(p)
	if a := f.m.byID[live].active; a != nil && a.requestID == p.requestID {
		t.Fatalf("the refusal did not end the recovery %d", p.requestID)
	}
	n := askedAfter(t, f, live, p)
	if !n.after.IsZero() && n.after.After(lostAt) {
		t.Errorf("the request after starts %s, later than the disabled period's loss at %s", fmtTime(n.after), fmtTime(lostAt))
	}
	checkResume(t, f, live, "disabled period then start")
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

// The safety net's window decision counts a full snapshot the producer already requires, wherever
// the requirement sits (the client's rewind after a timeout or give-up, the producer's own gap,
// another session's lane gap): a fresh session with a backlog past the window is reset, not
// marked lagging, since the recovery asked is a full snapshot. Without it the session lags.
func TestClientStart_NetCountsAFullSnapshotTheProducerRequires(t *testing.T) {
	for _, where := range []string{"none", "rewind", "producer gap", "another lane's gap"} {
		t.Run(where, func(t *testing.T) {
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
			for _, id := range []int{pre, live} {
				tr := f.m.byID[id]
				g := &gap{from: f.now().Add(-time.Hour), seq: 1 << 40}
				if where != "none" {
					g.asked = starts(nil).with(time.Time{})
				}
				switch where {
				case "rewind", "none":
					tr.rewind = g
				case "producer gap":
					tr.gap = g
				case "another lane's gap":
					tr.rewind = &gap{from: g.from, seq: g.seq}
					f.m.session(sid(1)).lane(id).gap = g
				}
				f.m.session(sid(2)).lane(id).checkpoint = f.now().Add(-3 * time.Hour)
			}
			// the window decision itself, asked directly: the gaps the cases set make the
			// trigger return before it (hasGaps), and the requests the next ticks send are
			// ordinary recoveries, so only this call tells whether the net counts the full
			// snapshot the producer requires
			enabled := func(int) bool { return true }
			id, outside := f.m.producerOutsideWindow(f.m.session(sid(2)), enabled)
			if where == "none" {
				if !outside {
					t.Fatalf("control: a session whose backlog is past the window with a timed rewind is not outside it")
				}
				before := n.calls()
				n.stale(2, 70*time.Minute, 5*time.Minute, func() bool { return f.lagging(2) || n.calls() > before })
				if !f.lagging(2) {
					t.Fatalf("control: a session with a timed rewind should lag (calls %d -> %d)", before, n.calls())
				}
				return
			}
			if outside {
				t.Errorf("producer %d is counted outside the window although it requires a full snapshot", id)
			}
		})
	}
}

// A timed cold start (an initial snapshot interval) is not a full snapshot: a start set after its
// request was refused owes no zero, the retry is timed and starts no later than the start the client
// set.
func TestClientStart_ATimedColdStartOwesNoFullSnapshot(t *testing.T) {
	s := defaultSettings()
	s.initialSnapshot = 30 * time.Minute
	f := newFeedWith(t, s, statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(live)
	p := f.lastSnapshot(live)
	if p.after.IsZero() {
		t.Fatalf("setup: the cold start asked a full snapshot")
	}
	f.refuse(p)
	start := f.now().Add(-5 * time.Minute)
	f.m.rewind(live, start, f.stamp())
	n := askedAfter(t, f, live, p)
	if n.after.IsZero() {
		t.Errorf("a timed cold start owes no full snapshot, the retry is one")
	}
	if n.after.After(start) {
		t.Errorf("the retry starts %s, later than the client's start %s", fmtTime(n.after), fmtTime(start))
	}
	checkResume(t, f, live, "timed cold start")
}
