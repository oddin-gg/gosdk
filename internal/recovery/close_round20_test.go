package recovery

import (
	"testing"
	"time"
)

// A producer the machine learns after the net's would-be reset was noted gets a lane in the
// session that holds no decision of that reset: its resume point follows its own rule, not the
// zero a never-written resetFrom holds, which a restart with an initial snapshot interval reads
// as a fresh lookback and so skips a client start still inside the window.
func TestSettledClose_LaneJoiningAfterTheNotedResetFollowsItsOwnRule(t *testing.T) {
	s := defaultSettings()
	s.initialSnapshot = 30 * time.Minute
	f := newFeedWith(t, s, 60)
	f.cat.hidden = map[int]bool{live: true}
	f.m = newMachine(f.cat, f.m.settings, f.out, f.clock, f.m.log, f.m.nextID)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	if f.m.byID[live] != nil {
		t.Fatal("setup: the live producer is known before it was taught")
	}
	sess := f.m.session(sid(1))
	f.m.beginClosing()
	f.m.noteWouldReset(sess)
	if !sess.wouldReset || len(sess.lanes) != 1 || !sess.lanes[0].resetNoted {
		t.Fatalf("setup: the reset is not noted for the one lane: %+v", sess.lanes)
	}
	noted := sess.lanes[0].resetFrom
	if noted.IsZero() {
		t.Fatal("setup: the noted lane has no start")
	}

	// a queued alive teaches the machine the live producer: its lane joins the session
	delete(f.cat.hidden, live)
	// the client started the producer a minute ago, inside the interval
	f.cat.from[live] = f.now().Add(-time.Minute)
	f.alive(live)
	l := sess.lane(live)
	if l == nil {
		t.Fatal("setup: the live producer's lane did not join the session")
	}
	if l.resetNoted {
		t.Fatal("a lane that joined after the reset was noted holds a decision of it")
	}
	f.m.publishResumePoints()
	point, ok := f.out.lastPoint(live)
	if ok && point.IsZero() {
		t.Fatalf("the late lane's point is the zero time, read from a reset it took no part in")
	}
	if got, _ := f.m.resumePoint(f.m.byID[live]); got.IsZero() || got.After(f.cat.from[live]) {
		t.Fatalf("the late lane's resume point is %s, want one no later than the client's start %s", fmtTime(got), fmtTime(f.cat.from[live]))
	}
	if got, _ := f.m.resumePoint(f.m.byID[pre]); got.After(noted) {
		t.Fatalf("the noted lane's point %s is after its recorded start %s", fmtTime(got), fmtTime(noted))
	}
}

// The net's zero-time reading of a lane that joined after the noted reset is its own: the
// session-wide note decides only for the lanes that took part in it.
func TestSettledClose_LaneJoiningAfterTheNotedResetAsksByItsOwnGap(t *testing.T) {
	f := newFeedWith(t, defaultSettings(), 60)
	f.cat.hidden = map[int]bool{live: true}
	f.m = newMachine(f.cat, f.m.settings, f.out, f.clock, f.m.log, f.m.nextID)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	sess := f.m.session(sid(1))
	f.m.beginClosing()
	f.m.noteWouldReset(sess)
	delete(f.cat.hidden, live)
	f.alive(live)
	l, tr := sess.lane(live), f.m.byID[live]
	sess.lane(pre).above = true
	if !f.m.netMayReset(sess) || !f.m.netGapAsksZero(sess, tr, l) || l.resetNoted {
		t.Fatalf("setup: may reset %v, own gap asks zero %v, noted %v", f.m.netMayReset(sess), f.m.netGapAsksZero(sess, tr, l), l.resetNoted)
	}
	if !f.m.netResetAsksZero(sess, tr, l) {
		t.Fatal("the late lane's own gap asks the zero time, and the net may reset the session, yet the net reads it as not asking")
	}
}
