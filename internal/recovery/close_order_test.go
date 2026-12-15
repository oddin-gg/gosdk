package recovery

import (
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// The close reaches the state the running machine would reach by handling the same facts in the same
// order with the same handlers: the essential facts first, the samples after them (rereads after each
// fact that moved an offset), the stale window of the samples kept, the safety net's reach over the
// whole session. These tests are the places where the close path had deviated from the running path.

// A sample judged on time against a fresh offset, with an on-time alive queued that would have
// corrected the offset first: the running actor handles the alive before the sample and finds it late,
// which keeps the full snapshot a lane that missed one may still ask.
func TestActorClose_SampleJudgedOnTimeIsReadAgainAfterAQueuedAliveMovedTheOffset(t *testing.T) {
	r := missedFullActor(t)
	r.clock.advance(time.Second)
	// the alive handled last was delayed by 5 s: the producer's clock reads 5 s behind, fresh
	delayed := r.stamp()
	r.a.onAlive(liveID, delayed.Wall().Add(-5*time.Second), delayed, true, 0)
	r.a.drain()
	r.clock.advance(time.Second)
	now := r.stamp()
	// queued before the close: an on-time alive, and a delivery generated 22 s before it was taken,
	// with the default 20 s limit: on time by the delayed offset (17 s), late by the corrected one
	r.a.onAlive(liveID, now.Wall(), now, true, 0)
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: now.Wall().Add(-22 * time.Second), taken: now})
	two := r.a.machine.session(sid(2)).lane(liveID)
	if two.late || two.lateSet || r.a.machine.owesFullSnapshot(r.a.machine.byID[liveID]) {
		t.Fatalf("setup: the lane is late already: %+v", two)
	}
	point, unhandled := closeWith(r, 2*time.Second)
	if unhandled != 0 || !point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and the zero time", unhandled, point)
	}
}

// Samples over the stale limit that are queued when the close comes put the lane above it, as the
// running machine would: the safety net could still reset the session, which opens a gap that asks
// the full snapshot the lane missed.
func TestActorClose_QueuedStaleSamplesMarkTheLaneAboveTheStaleLimit(t *testing.T) {
	r := missedFullActor(t)
	m := r.a.machine
	m.settings.staleLimit = 12 * time.Second
	m.settings.staleWindow = time.Second
	first := r.stamp()
	r.clock.advance(2 * time.Second)
	second := r.stamp()
	// both over the 12 s stale limit, under the 20 s inactivity limit, more than the window apart
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: first.Wall().Add(-15 * time.Second), taken: first})
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: second.Wall().Add(-15 * time.Second), taken: second})
	point, unhandled := closeWith(r, 2*time.Second)
	if unhandled != 0 || !point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and the zero time", unhandled, point)
	}
	if !m.session(sid(2)).lane(liveID).above {
		t.Fatal("the lane is not above the stale limit")
	}
}

// A queued sample that is not over the stale limit marks nothing, and a quiet lane that missed a
// full snapshot keeps the timed point (the settled term needs a reason).
func TestActorClose_QuietMissedFullLaneKeepsTheTimedPoint(t *testing.T) {
	r := missedFullActor(t)
	m := r.a.machine
	m.settings.staleLimit = 12 * time.Second
	now := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: now.Wall().Add(-2 * time.Second), taken: now})
	point, unhandled := closeWith(r, 2*time.Second)
	if unhandled != 0 || point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and a timed point", unhandled, point)
	}
	if first := restartFirstRequest(t, point); first.after.IsZero() {
		t.Fatal("the restart asks a full snapshot, want a timed request")
	}
}

// The safety net resets the whole session: a lane of another producer above the stale limit makes a
// gap for a quiet lane that missed a full snapshot, which asks one.
func TestSettledClose_AnotherProducersStaleLaneOfTheSameSessionOwesTheZero(t *testing.T) {
	t.Run("another producer's lane above", func(t *testing.T) {
		f, _ := missedFullQuiet(t)
		f.m.session(sid(2)).lane(live).above = true
		wantZeroAndFullRestart(t, closeSettled(t, f, 1, 2))
	})
	t.Run("no lane above", func(t *testing.T) {
		f, _ := missedFullQuiet(t)
		if point := closeSettled(t, f, 1, 2); point.IsZero() {
			t.Fatal("the point is the zero time, want a timed point")
		}
	})
	t.Run("a lane of another session above does not count", func(t *testing.T) {
		f, _ := missedFullQuiet(t)
		// session 1 has taken a message after the completions: no jump it keeps asks the zero
		f.live(1, pre, 0)
		f.live(1, live, 0)
		f.m.session(sid(1)).lane(live).above = true
		if point := closeSettled(t, f, 1, 2); point.IsZero() {
			t.Fatal("the point is the zero time, want a timed point")
		}
	})
	t.Run("a disabled producer's lane above does not count", func(t *testing.T) {
		f, _ := missedFullQuiet(t)
		f.m.session(sid(2)).lane(live).above = true
		f.cat.disabled[live] = true
		f.m.beginClosing()
		if f.m.netMayReset(f.m.session(sid(2))) {
			t.Fatal("the net could reset the session for a lane that is disabled")
		}
	})
}

// With an initial snapshot interval and no client start, a producer whose cold start was timed and
// asked no full snapshot does not take the zero time at the fallback: a restart reads the zero as
// "the interval back from its own now", later than the start of this one.
func TestUnhandledAtClose_TimedColdStartKeepsItsStartAtTheFallback(t *testing.T) {
	s := defaultSettings()
	s.initialSnapshot = 30 * time.Minute
	f := newFeedWith(t, s, statefulWindow)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	tr := f.m.byID[pre]
	// the real first request: timed (the interval back from the start), so it sets no full-asked flag
	if r := f.lastSnapshot(pre); r.after.IsZero() || tr.fullAsked {
		t.Fatalf("setup: the first request is not timed (after %s, fullAsked %v)", fmtTime(r.after), tr.fullAsked)
	}
	if tr.everRecovered || !f.m.clientStart(tr).IsZero() || tr.coldStart.IsZero() {
		t.Fatalf("setup: everRecovered %v clientStart %s coldStart %s", tr.everRecovered, fmtTime(f.m.clientStart(tr)), fmtTime(tr.coldStart))
	}
	published := tr.coldStart.Add(10 * time.Minute)
	tr.published = &published
	f.m.beginClosing()
	f.m.unhandledAtClose(nil)
	if tr.published == nil || tr.published.IsZero() || tr.published.After(tr.coldStart) {
		t.Fatalf("the point is %v, want a timed point no later than the cold start %s", tr.published, fmtTime(tr.coldStart))
	}
}

// The safety net's window check looks at every producer: with only the first producer needing a full
// snapshot, the second one's timed checkpoint beyond the window is still found, in either order.
func TestClientStart_NetWindowCheckFindsAnUnsafeTimedProducerBesideAFullOne(t *testing.T) {
	for _, full := range []int{pre, live} {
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
		timed := live
		if full == live {
			timed = pre
		}
		for _, id := range []int{pre, live} {
			f.m.session(sid(2)).lane(id).checkpoint = f.now().Add(-3 * time.Hour)
		}
		f.m.byID[full].rewind = &gap{from: f.now().Add(-time.Hour), seq: 1 << 40, asked: starts(nil).with(time.Time{})}
		id, outside := f.m.producerOutsideWindow(f.m.session(sid(2)), func(int) bool { return true })
		if !outside || id != timed {
			t.Errorf("full %d: outside %v producer %d, want producer %d outside the window", full, outside, id, timed)
		}
	}
}

// A sample read at the close marks the lane above the stale limit only where the running machine
// would (sample): not while a recovery of the producer is in flight, a gap is open, a reset is
// pending or under way, nor for a sample taken before the last pause or before one the lane took
// later.
func TestSampleAtClose_MarksAboveOnlyWhereTheRunningMachineWould(t *testing.T) {
	cases := []struct {
		name  string
		setUp func(f *feed, s *session, l *lane, tr *track, taken Stamp)
		above bool
		// newer posts the sample of the generation after the session's: the one a reset under
		// way accepts (machine.current), not the generation it is replacing
		newer bool
	}{
		{"control", func(*feed, *session, *lane, *track, Stamp) {}, true, false},
		{"recovery in flight", func(_ *feed, _ *session, _ *lane, tr *track, _ Stamp) { tr.active = &active{} }, false, false},
		{"gap open", func(f *feed, _ *session, _ *lane, tr *track, _ Stamp) {
			tr.gap = &gap{from: f.now().Add(-time.Minute), seq: 1 << 40}
		}, false, false},
		{"reset pending", func(_ *feed, s *session, _ *lane, _ *track, _ Stamp) { s.pending = &pendingReset{} }, false, false},
		{"reset under way", func(_ *feed, s *session, _ *lane, _ *track, _ Stamp) { s.underway = 1 }, false, true},
		{"newer generation, no reset (control)", func(*feed, *session, *lane, *track, Stamp) {}, true, true},
		{"taken before the pause", func(_ *feed, _ *session, _ *lane, tr *track, taken Stamp) { tr.pausedUntil = taken.mono }, false, false},
		{"a later sample was read", func(_ *feed, _ *session, l *lane, _ *track, taken Stamp) {
			l.sampled, l.sampledAt = true, taken.mono+time.Second
		}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, _ := missedFullQuiet(t)
			f.m.settings.staleLimit = 12 * time.Second
			s := f.m.session(sid(2))
			l, tr := s.lane(pre), f.m.byID[pre]
			l.above = false
			taken := f.stamp()
			c.setUp(f, s, l, tr, taken)
			gen := f.gen(2)
			if c.newer {
				gen = s.gen + 1
			}
			if !f.m.current(s, gen) {
				t.Fatalf("setup: generation %d is not current for the session (gen %d, underway %d)", gen, s.gen, s.underway)
			}
			f.m.sampleAtClose(factProcessed{gen: gen, session: sid(2), producer: pre, generatedAt: taken.Wall().Add(-15 * time.Second), taken: taken})
			if l.above != c.above {
				t.Fatalf("above = %v, want %v", l.above, c.above)
			}
		})
	}
}

// The net resets the whole session on an enabled lane's account, and the reset opens a gap for
// every lane of it, a disabled producer's included (reset: loseLane for each). A lane of a
// disabled producer that missed a full snapshot owes the zero then; a stale lane of a disabled
// producer is no reason for the net to reset.
func TestSettledClose_NetMayResetFromAnEnabledLaneCountsADisabledProducersLane(t *testing.T) {
	owes := func(t *testing.T, disabled map[int]bool, above int) bool {
		f, _ := missedFullQuiet(t)
		s := f.m.session(sid(2))
		s.lane(above).above = true
		for id := range disabled {
			f.cat.disabled[id] = true
		}
		f.m.beginClosing()
		f.m.settleAtClose()
		return f.m.owesFullSnapshot(f.m.byID[pre])
	}
	if !owes(t, nil, live) {
		t.Fatal("control: the point is timed with another producer's lane above")
	}
	if !owes(t, map[int]bool{pre: true}, live) {
		t.Fatal("the lane of a disabled producer that missed a full snapshot does not owe the zero though an enabled lane may bring the reset")
	}
	if owes(t, map[int]bool{pre: true, live: true}, live) {
		t.Fatal("a stale lane of a disabled producer made the net's reset possible")
	}
}

// i2: a session closure queued at the close removes the producer's only gap, which the running loop
// handles before the samples: the stale samples of the session that missed a full snapshot then
// mark its lane above the stale limit (no gap pauses the net any more), and the point is the zero.
func TestActorClose_QueuedClosureRemovingTheOnlyGapLeavesTheSurvivingSessionsSamplesTheZero(t *testing.T) {
	r := missedFullActor(t)
	m := r.a.machine
	m.settings.staleLimit = 12 * time.Second
	m.settings.staleWindow = time.Second
	// session 1 takes a message after its completion (no jump keeps the zero), then loses its queue:
	// the producer's only gap is timed, and session 1's closure is queued
	at := r.stamp()
	r.a.handle(factProcessed{gen: 2, session: sid(1), producer: liveID, generatedAt: at.Wall(), taken: at})
	r.a.handle(factChannelLost{session: sid(1), gen: 2})
	tr := m.byID[liveID]
	if g := m.session(sid(1)).lane(liveID).gap; tr.active != nil || g == nil || g.asked.fullSnapshot() || r.timestampForRecovery(liveID).IsZero() {
		t.Fatalf("setup: active %v gap %+v point %v", tr.active != nil, g, r.timestampForRecovery(liveID))
	}
	first := r.stamp()
	r.clock.advance(2 * time.Second)
	second := r.stamp()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: first.Wall().Add(-15 * time.Second), taken: first})
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: second.Wall().Add(-15 * time.Second), taken: second})
	point, unhandled := closeWith(r, 2*time.Second, factClosed{session: sid(1)})
	if unhandled != 0 || !point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and the zero time", unhandled, point)
	}
}

// i7: a session opened by a queued opening has its lane when its samples are handled, as in the
// running loop: a late delivery of it, with a full snapshot still to be asked for the lane that
// opened while one was in flight, keeps the zero.
func TestActorClose_SamplesOfASessionOpenedByAQueuedOpeningAreHandled(t *testing.T) {
	r := missedFullActor(t)
	m := r.a.machine
	m.settings.staleLimit = 12 * time.Second
	m.settings.staleWindow = time.Second
	// the session that missed the snapshot goes; a new one opens at the close, a full snapshot
	// being asked for it by nothing yet
	r.a.handle(factClosed{session: sid(2)})
	if r.timestampForRecovery(liveID).IsZero() {
		t.Fatal("setup: the point is the zero time already")
	}
	r.clock.advance(30 * time.Second)
	opened := r.stamp()
	r.a.postEssential(factOpened{session: sid(3), interest: types.AllMessageInterest, at: opened})
	r.a.postEssential(factChannelReopened{session: sid(3), gen: 1})
	r.a.postSample(factProcessed{gen: 1, session: sid(3), producer: liveID, generatedAt: opened.Wall().Add(-time.Hour), taken: opened})
	point, unhandled := closeWith(r, 2*time.Second)
	if unhandled != 0 {
		t.Fatalf("unhandled %d", unhandled)
	}
	l := m.session(sid(3)).lane(liveID)
	if l == nil || !l.lateSet {
		t.Fatalf("the sample of the opened session was not handled: lane %+v (point %v)", l, point)
	}
}

// i1: a lane holds a full snapshot through the jump of a completion it has not taken anything
// after (heldAsked), and the net could reset its session because a lane of another producer is above
// the stale limit: the reset opens the lane's gap with that zero, as the net builds it (laneHeldAsked),
// so the point is the zero though the lane never missed a full snapshot.
func TestSettledClose_LaneHoldingAFullSnapshotThroughAJumpOwesTheZeroWhenTheNetMayReset(t *testing.T) {
	setUp := func(t *testing.T) *feed {
		f, _ := missedFullQuiet(t)
		one := f.m.session(sid(1))
		if one.lane(pre).missedFull || !f.m.laneHeldAsked(f.m.byID[pre], one, one.lane(pre), one.lane(pre).start()).fullSnapshot() {
			t.Fatal("setup: session 1's lane of the producer does not hold a full snapshot through a jump")
		}
		return f
	}
	t.Run("the net may reset the session", func(t *testing.T) {
		f := setUp(t)
		f.m.session(sid(1)).lane(live).above = true
		wantZeroAndFullRestart(t, closeSettled(t, f, 1, 2))
	})
	t.Run("the net may not", func(t *testing.T) {
		f := setUp(t)
		if point := closeSettled(t, f, 1, 2); point.IsZero() {
			t.Fatal("the point is the zero time, want a timed point")
		}
	})
	t.Run("the lane took a message after the jump", func(t *testing.T) {
		f := setUp(t)
		f.live(1, pre, 0)
		f.live(1, live, 0)
		f.m.session(sid(1)).lane(live).above = true
		if point := closeSettled(t, f, 1, 2); point.IsZero() {
			t.Fatal("the point is the zero time, want a timed point")
		}
	})
}
