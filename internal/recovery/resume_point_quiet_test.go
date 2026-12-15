package recovery

import (
	"errors"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// The resume point of a lane that missed a full snapshot (missedFull) is the zero time unless the
// lane is quiet (lane.quiet): the rule lists what keeps a lane from being quiet, and these tests
// pin that list from three sides: every lane field is classified, every place that opens a lane's
// gap is classified, and each state in the list holds the point at the zero time on its own.

// missedFullFeed is session 2 opened during a second full snapshot of the producer, which then
// completed for session 1 only: session 2's lane has missedFull and nothing else.
func missedFullFeed(t *testing.T) (*feed, *lane) {
	t.Helper()
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1)
	f.complete(l, 1)
	f.advance(10 * time.Second)
	f.alive(pre)
	f.alive(live)
	ln := f.m.session(sid(2)).lane(pre)
	if !ln.missedFull || !ln.quiet() {
		t.Fatalf("setup: missedFull %v quiet %v", ln.missedFull, ln.quiet())
	}
	return f, ln
}

// pending names the states of quiet's list the lane is in, so a test can show that exactly one
// of them holds the point.
func pending(l *lane) []string {
	var out []string
	add := func(name string, on bool) {
		if on {
			out = append(out, name)
		}
	}
	add("gap", l.gap != nil)
	add("late", l.late)
	add("lateSet", l.lateSet)
	add("held", len(l.held) > 0)
	add("disabledSet", l.disabledSet)
	add("above", l.above)
	return out
}

// laneFieldClass says, for every field of lane, whether quiet reads it (listed) or why it can open
// no gap, late start or full request unprompted (inert). A new field fails the test below until it
// is put here, which is the moment to decide.
var laneFieldClass = map[string]string{
	"producer":     "inert: identity",
	"checkpoint":   "inert: a value; a gap opens from it only through an opener listed in gapOpeners",
	"gap":          "listed",
	"disabledSet":  "listed",
	"disabledFrom": "inert: read with disabledSet",
	"hasLoss":      "inert: set by the openers with the gap, never opens one",
	"lossFrom":     "inert: read with hasLoss",
	"unclocked":    "inert: places a point, opens nothing",
	"unclockedAt":  "inert: read with unclocked",
	"unclockedTo":  "inert: read with unclocked",
	"age":          "inert: a sample, read with above and late",
	"hasAge":       "inert: read with age",
	"lastAt":       "inert: a take; a quiet lane turning late is quietAtClose and quietStartsWithAlive",
	"taken":        "inert: read with lastAt",
	"above":        "listed",
	"aboveSince":   "inert: read with above",
	"sampledAt":    "inert: read with the sample",
	"sampled":      "inert: read with the sample",
	"late":         "listed",
	"lateSet":      "listed",
	"lateFrom":     "inert: read with lateSet",
	"lateAsked":    "inert: only with lateSet",
	"missedFull":   "the flag quiet is read for (owesFullSnapshot)",
	"genuine":      "inert: only with lateSet",
	"held":         "listed",
	"lateAt":       "inert: read with lateSet",
	"evGen":        "inert: evidence of a queue generation",
	"jumps":        "inert: starts a loss or a late spell would take (heldAsked); the loss is lossNeedsFull at the close",
}

func TestLaneQuietCoversEveryLaneField(t *testing.T) {
	typ := reflect.TypeFor[lane]()
	seen := map[string]bool{}
	for i := range typ.NumField() {
		name := typ.Field(i).Name
		seen[name] = true
		if _, ok := laneFieldClass[name]; !ok {
			t.Errorf("lane.%s is not classified: can it open a gap, a late start or a full snapshot request? list it in lane.quiet, or say why not here", name)
		}
	}
	for name := range laneFieldClass {
		if !seen[name] {
			t.Errorf("laneFieldClass names %s, which lane no longer has", name)
		}
	}
	for name, class := range laneFieldClass {
		listed := class == "listed"
		inQuiet := slices.Contains([]string{"gap", "late", "lateSet", "held", "disabledSet", "above"}, name)
		if listed != inQuiet {
			t.Errorf("lane.%s: class %q does not match the fields pending() names for quiet", name, class)
		}
	}
}

// gapOpeners classifies every place of machine.go that opens a lane's gap: the state a lane is in
// just before it, so that a lane that missed a full snapshot cannot be quiet there with the point
// timed, unless the opener is a loss of the queue, covered at the close by lossNeedsFull.
var gapOpeners = map[string]string{
	"addLane":             "a lane of a producer with no recovery yet gets its seed gap at once (asksFullSnapshot)",
	"missedToggle":        "an enable seen after a session's registration: the lane has the gap at once",
	"start":               "the feed's start gives every lane its seed gap",
	"loseLane":            "loss of the queue, from a quiet lane: covered at the close by lossNeedsFull (TestEveryGapOpenerFromAMissedFullLaneIsCovered)",
	"retryWhatWasDropped": "a discard reaches a lane that a recovery awaits, which has a gap already",
	"enabledAgain":        "from disabledSet, which keeps the lane from being quiet (TestEveryGapOpenerFromAMissedFullLaneIsCovered)",
	"trigger":             "the safety net's reset, from above (TestEveryGapOpenerFromAMissedFullLaneIsCovered)",
}

func TestEveryGapOpenerFromAMissedFullLaneIsCovered_Sources(t *testing.T) {
	src, err := os.ReadFile("machine.go")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	funcRE := regexp.MustCompile(`^func (?:\([^)]*\) )?(\w+)\(`)
	openRE := regexp.MustCompile(`\bl\.gap = m\.openGap\(`)
	found := map[string]bool{}
	for i, line := range lines {
		if !openRE.MatchString(line) {
			continue
		}
		for j := i; j >= 0; j-- {
			if m := funcRE.FindStringSubmatch(lines[j]); m != nil {
				found[m[1]] = true
				break
			}
		}
	}
	if len(found) == 0 {
		t.Fatal("no gap opener found in machine.go: the pattern is stale")
	}
	for name := range gapOpeners {
		if !found[name] {
			t.Errorf("gapOpeners names %s, which no longer opens a lane's gap", name)
		}
	}
	for name := range found {
		if _, ok := gapOpeners[name]; !ok {
			t.Errorf("%s opens a lane's gap and is not classified in gapOpeners: from which lane state can it, and does lane.quiet exclude it?", name)
		}
	}
}

// each state quiet lists holds the point at the zero time by itself, and lane.quiet is false in it
func TestMissedFullLaneNotQuietHoldsTheZeroPoint(t *testing.T) {
	cases := []struct {
		name  string
		field string
		do    func(t *testing.T, f *feed, ln *lane)
	}{
		{"late", "late", func(t *testing.T, f *feed, ln *lane) {
			// a sample older than the limit and younger than the stale limit: the delay check
			// says late, and no late start is kept before a delivery proves it
			at := f.now().Add(-40 * time.Second)
			f.m.sample(f.m.session(sid(2)), ln, f.m.byID[pre], at, f.stamp())
			f.advance(time.Second)
		}},
		{"lateSet", "lateSet", func(t *testing.T, f *feed, ln *lane) { f.live(2, pre, 40*time.Second) }},
		{"held", "held", func(t *testing.T, f *feed, ln *lane) {
			at := f.now().Add(-time.Minute)
			f.m.sessionAlive(sid(2), f.gen(2), pre, at, at, f.stamp(), true, true)
		}},
		{"disabledSet", "disabledSet", func(t *testing.T, f *feed, ln *lane) {
			f.cat.setDisabled(pre, true)
			f.advance(time.Second)
		}},
		{"above", "above", func(t *testing.T, f *feed, ln *lane) {
			// over the stale limit, before the next tick judges anything
			at := f.now().Add(-3 * time.Minute)
			f.m.sample(f.m.session(sid(2)), ln, f.m.byID[pre], at, f.stamp())
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, ln := missedFullFeed(t)
			c.do(t, f, ln)
			if got := pending(ln); !slices.Equal(got, []string{c.field}) && !(c.field == "lateSet" && slices.Equal(got, []string{"late", "lateSet"})) {
				t.Fatalf("setup: pending states %v, want only %s", got, c.field)
			}
			if ln.quiet() {
				t.Fatal("the lane is quiet")
			}
			tr := f.m.byID[pre]
			if f.m.asksFullSnapshot(tr) {
				t.Fatal("setup: the request predicate asks the full snapshot already: the field would be no holder")
			}
			if !f.m.owesFullSnapshot(tr) {
				t.Fatal("owesFullSnapshot is false")
			}
			point := closedPoint(t, f, 1, 2)
			if !point.IsZero() {
				t.Errorf("point %s, want the zero time", fmtTime(point))
			}
			if first := restartFirstRequest(t, point); !first.after.IsZero() {
				t.Errorf("restart asks %s, want a full snapshot", fmtTime(first.after))
			}
		})
	}
}

// gap is the sixth state: the request predicate asks the full snapshot, so quiet's gap test is
// no holder of its own (equivalent when dropped from quiet) but a lane with a gap is not quiet.
func TestMissedFullLaneWithAGapIsNotQuiet(t *testing.T) {
	f, ln := missedFullFeed(t)
	f.lost(2)
	f.reopened(2)
	if ln.gap == nil || ln.quiet() || !f.m.owesFullSnapshot(f.m.byID[pre]) {
		t.Fatalf("gap %+v quiet %v", ln.gap, ln.quiet())
	}
}

// A quiet lane that merely opened during a full snapshot keeps the timed point: the common
// startup case.
func TestMissedFullQuietLaneKeepsTheTimedPoint(t *testing.T) {
	f, ln := missedFullFeed(t)
	if !ln.quiet() || f.m.owesFullSnapshot(f.m.byID[pre]) {
		t.Fatal("the lane is not quiet or the full snapshot is owed")
	}
	if point := closedPoint(t, f, 1, 2); point.IsZero() {
		t.Fatal("the point is the zero time")
	}
}

// The openers that start from a quiet or a listed lane: before the opener the lane is not quiet
// (disabledSet, above), or it is quiet and the loss that opens its gap is covered at the close by
// lossNeedsFull; after it the gap exists and the full snapshot is owed.
func TestEveryGapOpenerFromAMissedFullLaneIsCovered(t *testing.T) {
	cases := []struct {
		name   string
		before func(f *feed, ln *lane)
		open   func(f *feed, ln *lane)
		// atClose says the opener is a loss of the queue, from a quiet lane
		atClose bool
	}{
		{"lost queue", func(f *feed, ln *lane) {}, func(f *feed, ln *lane) { f.lost(2); f.reopened(2) }, true},
		{"disable then enable", func(f *feed, ln *lane) {
			f.cat.setDisabled(pre, true)
			f.advance(time.Second)
		}, func(f *feed, ln *lane) {
			f.cat.setDisabled(pre, false)
			f.advance(time.Second)
		}, false},
		{"net reset", func(f *feed, ln *lane) {
			at := f.now().Add(-3 * time.Minute)
			f.m.sample(f.m.session(sid(2)), ln, f.m.byID[pre], at, f.stamp())
		}, func(f *feed, ln *lane) {
			f.m.trigger(f.m.session(sid(2)), f.m.byID[pre], 3*time.Minute, f.m.mono())
		}, false},
		{"late then on time", func(f *feed, ln *lane) { f.live(2, pre, 40*time.Second) }, func(f *feed, ln *lane) {
			f.runWithAlives(3 * time.Minute)
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, ln := missedFullFeed(t)
			c.before(f, ln)
			s := f.m.session(sid(2))
			switch {
			case c.atClose:
				if !ln.quiet() || !f.m.lossNeedsFull(s, ln) {
					t.Fatalf("a loss from a quiet lane is not covered at the close: quiet %v", ln.quiet())
				}
			case ln.quiet():
				t.Fatalf("the lane is quiet just before the opener, which would publish the timed point: pending %v", pending(ln))
			}
			c.open(f, ln)
			if ln.gap == nil {
				t.Fatalf("the opener opened no gap (lane %+v)", pending(ln))
			}
			if !f.m.owesFullSnapshot(f.m.byID[pre]) {
				t.Fatal("after the opener the full snapshot is not owed")
			}
		})
	}
}

// An alive left unhandled at the close that would make a lane late: the lane that missed a full
// snapshot would hold the zero, so the start recorded is the zero time, as handling makes it. A
// lane that did not miss one records its last take's checkpoint.
func TestQuietStartsWithAliveRecordsTheZeroForAMissedFullLane(t *testing.T) {
	f, p, l := secondFullInFlight(t)
	f.complete(p, 1, 2)
	f.complete(l, 1, 2)
	// session 2's lane is not a holder (it saw both completions, missedFull cleared, as its
	// peers); make it take something and fall silent
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.advance(25 * time.Second)
	two := f.m.session(sid(2)).lane(pre)
	two.missedFull = true
	starts := map[int]time.Time{}
	f.m.quietStartsWithAlive(pre, f.stamp().mono, func(p int, at time.Time) {
		if cur, ok := starts[p]; !ok || at.Before(cur) {
			starts[p] = at
		}
	})
	if at, ok := starts[pre]; !ok || !at.IsZero() {
		t.Fatalf("the start recorded for the unhandled alive is %s (%v), want the zero time", fmtTime(at), ok)
	}
	two.missedFull = false
	one := f.m.session(sid(1)).lane(pre)
	starts = map[int]time.Time{}
	f.m.quietStartsWithAlive(pre, f.stamp().mono, func(p int, at time.Time) { starts[p] = at })
	if at, ok := starts[pre]; !ok || at.IsZero() || !at.Equal(one.checkpointAt(one.lastAt)) {
		t.Fatalf("a lane that missed nothing records %s (%v), want its last take's checkpoint", fmtTime(at), ok)
	}
}

// The same through the handled alive: the lane turns late at the close and the point is the zero
// time (missedFull and lateSet), which is what the unhandled record above matches.
func TestQuietStartsWithAliveMatchesHandlingTheAlive(t *testing.T) {
	f, ln := missedFullFeed(t)
	f.live(2, pre, 0)
	f.clock.advance(25 * time.Second)
	f.m.beginClosing()
	f.alive(pre)
	f.m.quietLanesAtClose()
	if !ln.lateSet {
		t.Fatal("setup: handling the alive does not make the lane late")
	}
	if !f.m.owesFullSnapshot(f.m.byID[pre]) {
		t.Fatal("handled, the full snapshot is not owed")
	}
}

// The owed zero of a full snapshot in flight survives the close of the session whose gap asked
// it, while a remaining lane is late (or holds an unjudged late alive): lateAgain and
// lateOverRecovery would keep the zero for it.
func TestFullSnapshotInFlightOverALateLaneStaysOwedWhenTheGapOwnerCloses(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "late lane"
		if held {
			name = "late alive held"
		}
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			f.open(1, all)
			f.open(2, all)
			f.startFeed()
			f.alive(pre)
			f.alive(live)
			f.complete(f.lastSnapshot(pre), 1, 2)
			f.complete(f.lastSnapshot(live), 1, 2)
			f.advance(time.Second)
			if held {
				// a take after the completions retires their jumps (heldFull is no holder)
				f.live(2, pre, 0)
				f.advance(time.Second)
				at := f.now().Add(-time.Minute)
				f.m.sessionAlive(sid(2), f.gen(2), pre, at, at, f.stamp(), true, true)
			} else {
				f.live(2, pre, 40*time.Second)
			}
			two := f.m.session(sid(2)).lane(pre)
			if held && (len(two.held) != 1 || two.heldFull() || two.lateSet) {
				t.Fatalf("setup: held %d heldFull %v lateSet %v", len(two.held), two.heldFull(), two.lateSet)
			}
			if two.lateAsked.fullSnapshot() {
				t.Fatalf("setup: lateAsked already holds the zero")
			}
			f.lost(1)
			f.reopened(1)
			f.alive(pre)
			tr := f.m.byID[pre]
			if tr.active == nil || !tr.active.after.IsZero() {
				t.Fatalf("setup: no full snapshot in flight (%+v)", tr.active)
			}
			f.close(1)
			if one := f.m.session(sid(1)); one != nil {
				t.Fatal("setup: session 1 is still open")
			}
			if tr.active == nil || !tr.active.after.IsZero() || f.m.asksFullSnapshot(tr) {
				t.Fatalf("setup: active %+v, asksFullSnapshot %v", tr.active, f.m.asksFullSnapshot(tr))
			}
			if !f.m.owesFullSnapshot(tr) {
				t.Fatal("the full snapshot in flight over a late lane is not owed after the gap owner closed")
			}
			if point := closedPoint(t, f, 2); !point.IsZero() {
				t.Errorf("point %s, want the zero time", fmtTime(point))
			}
		})
	}
}

// A session opened during a second full snapshot, which completed without it: its lane has
// missedFull and is quiet. Its queue is lost as the close comes. Handled, the loss opens the gap
// that asks the full snapshot and the point is the zero time; left unhandled, the point must be
// the zero time as well (lossNeedsFull), not the lane's timed start.
func TestActor_LossOfAQuietMissedFullLaneLeftUnhandledAtTheClosePublishesTheZero(t *testing.T) {
	run := func(finishWait time.Duration) (point time.Time, unhandled uint64) {
		r := newActorRig(t)
		blockRecoveryPosts(r)
		r.startWith(types.AllMessageInterest, 1)
		r.postAlive(liveID, true)
		r.a.drain()
		first := r.a.machine.byID[liveID].active.requestID
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: first, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: first})
		// session 1's queue is lost while it keeps the completion's jump: the second full
		// snapshot is asked
		r.clock.advance(time.Second)
		r.a.handle(factChannelLost{session: sid(1), gen: 1})
		r.a.handle(factChannelReopened{session: sid(1), gen: 2})
		r.postAlive(liveID, true)
		r.a.drain()
		second := r.a.machine.byID[liveID].active
		if second == nil || !second.after.IsZero() {
			t.Fatalf("setup: no second full snapshot in flight (%+v)", second)
		}
		// session 2 opens during it, and it completes for session 1 alone
		r.a.handle(factOpened{session: sid(2), interest: types.AllMessageInterest, at: r.stamp()})
		r.a.handle(factChannelReopened{session: sid(2), gen: 1})
		r.a.handle(factSnapshotComplete{session: sid(1), producer: liveID, requestID: second.requestID, taken: r.stamp()})
		r.a.handle(factMarkerSettled{session: sid(1), producer: liveID, requestID: second.requestID})
		r.clock.advance(time.Second)
		r.postAlive(liveID, true)
		r.a.drain()
		m := r.a.machine
		two := m.session(sid(2)).lane(liveID)
		if !two.missedFull || !two.quiet() || m.byID[liveID].active != nil {
			t.Fatalf("setup: missedFull %v quiet %v active %+v", two.missedFull, two.quiet(), m.byID[liveID].active)
		}
		if m.owesFullSnapshot(m.byID[liveID]) {
			t.Fatal("setup: the full snapshot is owed already")
		}
		r.a.finishWait = finishWait
		r.a.postEssential(factChannelLost{session: sid(2), gen: 1})
		r.closeBeforeRunning()
		return r.timestampForRecovery(liveID), r.a.counters.unhandledAtClose.Load()
	}
	for _, c := range []struct {
		name       string
		finishWait time.Duration
		left       uint64
	}{{"handled", 2 * time.Second, 0}, {"left unhandled", 0, 1}} {
		t.Run(c.name, func(t *testing.T) {
			point, left := run(c.finishWait)
			if left != c.left {
				t.Fatalf("unhandled-at-close = %d, want %d", left, c.left)
			}
			if !point.IsZero() {
				t.Fatalf("the point = %v, want the zero time (a full snapshot)", point)
			}
		})
	}
}

// Renumbering a covered gap takes the zero off gap.asked and keeps every timed start next to it
// (withoutFullSnapshot, not a clear): a recovery that asks again after a refusal needs the zero
// and the timed start (inside the edge margin) both, a completion leaves the timed start.
func TestRenumberingKeepsTheTimedStartsAlongsideTheZero(t *testing.T) {
	timed := func(f *feed) time.Time { return f.now().Add(-10 * time.Minute) }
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
		at := timed(f)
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

// A timed recovery in flight over a late lane owes nothing: only a full snapshot in flight does
// (the lane's lateAgain and lateOverRecovery keep that one's zero), so the point stays timed.
func TestTimedRecoveryInFlightOverALateLaneKeepsTheTimedPoint(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.open(2, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1, 2)
	f.complete(f.lastSnapshot(live), 1, 2)
	f.advance(time.Second)
	f.live(1, pre, 0)
	f.live(2, pre, 0)
	f.advance(time.Second)
	f.sessionAlive(1, pre)
	f.sessionAlive(2, pre)
	f.live(2, pre, 40*time.Second)
	f.lost(1)
	f.reopened(1)
	f.alive(pre)
	tr := f.m.byID[pre]
	two := f.m.session(sid(2)).lane(pre)
	if tr.active == nil || tr.active.after.IsZero() || !two.lateSet || two.lateAsked.fullSnapshot() || two.heldFull() {
		t.Fatalf("setup: active %+v late %v lateAsked %v", tr.active, two.lateSet, two.lateAsked)
	}
	if f.m.owesFullSnapshot(tr) {
		t.Fatal("a timed recovery in flight over a late lane makes the full snapshot owed")
	}
}

// An unhandled alive that would make a lane late records the zero time too when the late start
// would reach back past a recovery that was a full snapshot (heldAsked), not only for missedFull.
func TestQuietStartsWithAliveRecordsTheZeroWhereTheLateStartKeepsAFullJump(t *testing.T) {
	f := newFeed(t)
	f.open(1, all)
	f.startFeed()
	f.alive(pre)
	f.alive(live)
	f.complete(f.lastSnapshot(pre), 1)
	f.complete(f.lastSnapshot(live), 1)
	f.advance(time.Second)
	f.live(1, pre, 0)
	l := f.m.session(sid(1)).lane(pre)
	// a full snapshot completed after that take: its jump is kept until the lane takes more
	l.jump(f.m.mono(), time.Time{}, false)
	if l.missedFull || !l.heldFull() && !f.m.heldAsked(f.m.byID[pre], f.m.session(sid(1)), l, l.checkpointAt(l.lastAt)).fullSnapshot() {
		t.Fatalf("setup: missedFull %v, no full jump kept", l.missedFull)
	}
	f.clock.advance(25 * time.Second)
	var got time.Time
	var ok bool
	f.m.quietStartsWithAlive(pre, f.stamp().mono, func(_ int, at time.Time) { got, ok = at, true })
	if !ok || !got.IsZero() {
		t.Fatalf("the start recorded is %s (%v), want the zero time", fmtTime(got), ok)
	}
}
